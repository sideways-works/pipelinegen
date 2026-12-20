package cli

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/cgi" //nolint:gosec // serves the test's own remote; the Go in use is far past the CVE
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/toolcalls"
	"github.com/sideways-works/pipelinegen/internal/train"
	"github.com/sideways-works/pipelinegen/plugin"
)

// These tests run whole trains through the calls the generated Concourse pipeline makes, each step a
// process of its own in a working directory shaped as its task's inputs and outputs, with the
// environment the runner gives that task: the train step, the sweep's planning and write steps, and
// each suite's start, batches, batch ends and end. The code's remote is private: it answers only a
// token that may do what is asked, over HTTPS, as a private GitHub repository does, and the GitHub API
// answers only the token of each call's purpose.

// privateRemote serves a bare repository over git's smart HTTP behind HTTPS and Basic auth: a token
// that reads fetches, a token that writes pushes only the refs it may.
type privateRemote struct {
	base, bare, caFile string
	handler            http.Handler
	reads              map[string]bool
	// writes are the ref prefixes each token may push.
	writes map[string][]string

	mu      sync.Mutex
	refused []string
}

func newPrivateRemote(t *testing.T, root string, reads map[string]bool, writes map[string][]string) *privateRemote {
	t.Helper()

	bare := filepath.Join(root, "o", "r.git")

	for _, args := range [][]string{
		{"init", "-q", "--bare", bare},
		{"-C", bare, "symbolic-ref", "HEAD", "refs/heads/main"},
		{"-C", bare, "config", "uploadpack.allowFilter", "true"},
		{"-C", bare, "config", "uploadpack.allowAnySHA1InWant", "true"},
		{"-C", bare, "config", "http.receivepack", "true"},
	} {
		if out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}

	execPath, err := exec.CommandContext(t.Context(), "git", "--exec-path").Output()
	if err != nil {
		t.Fatal(err)
	}

	p := &privateRemote{bare: bare, reads: reads, writes: writes}
	p.handler = &cgi.Handler{
		Path: filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend"),
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
	}

	srv := httptest.NewTLSServer(p)
	t.Cleanup(srv.Close)

	p.base = srv.URL
	p.caFile = filepath.Join(t.TempDir(), "ca.pem")

	if err := os.WriteFile(p.caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}

	return p
}

func (p *privateRemote) remote() string { return p.base + "/o/r.git" }

func (p *privateRemote) refuse(w http.ResponseWriter, code int, why string) {
	p.mu.Lock()
	p.refused = append(p.refused, why)
	p.mu.Unlock()

	if code == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
	}

	http.Error(w, why, code)
}

func (p *privateRemote) refusals() []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return slices.Clone(p.refused)
}

func (p *privateRemote) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	service := r.URL.Query().Get("service")
	if service == "" {
		service = filepath.Base(r.URL.Path)
	}

	token := ""

	if basic, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Basic "); ok {
		if raw, err := base64.StdEncoding.DecodeString(basic); err == nil {
			_, token, _ = strings.Cut(string(raw), ":")
		}
	}

	_, writes := p.writes[token]

	switch {
	case token == "" || !p.reads[token] && !writes:
		p.refuse(w, http.StatusUnauthorized, service+" "+r.URL.Path+": no token it knows")

		return
	case service == "git-upload-pack" && !p.reads[token]:
		p.refuse(w, http.StatusForbidden, "fetch with a token that may not read")

		return
	case service == "git-receive-pack" && !writes:
		p.refuse(w, http.StatusForbidden, "push with a token that may not write")

		return
	}

	if r.Method == http.MethodPost && service == "git-receive-pack" {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		refs, err := pushedRefs(body, r.Header.Get("Content-Encoding") == "gzip")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		for _, ref := range refs {
			if !slices.ContainsFunc(p.writes[token], func(prefix string) bool { return strings.HasPrefix(ref, prefix) }) {
				p.refuse(w, http.StatusForbidden, "push of "+ref+" with a token that may not push it")

				return
			}
		}

		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
		r.Header.Del("Transfer-Encoding")
	}

	p.handler.ServeHTTP(w, r)
}

// pushedRefs are the refs a receive-pack request's commands update: its pkt-lines up to the flush.
func pushedRefs(body []byte, gzipped bool) ([]string, error) {
	var in io.Reader = bytes.NewReader(body)

	if gzipped {
		z, err := gzip.NewReader(in)
		if err != nil {
			return nil, err //nolint:wrapcheck // the test's server
		}

		in = z
	}

	br := bufio.NewReader(in)

	var refs []string

	for {
		var size [4]byte
		if _, err := io.ReadFull(br, size[:]); err != nil {
			return nil, err //nolint:wrapcheck // the test's server
		}

		n, err := strconv.ParseUint(string(size[:]), 16, 16)
		if err != nil {
			return nil, err //nolint:wrapcheck // the test's server
		}

		if n == 0 {
			return refs, nil
		}

		line := make([]byte, n-4)
		if _, err := io.ReadFull(br, line); err != nil {
			return nil, err //nolint:wrapcheck // the test's server
		}

		cmd, _, _ := strings.Cut(strings.TrimRight(string(line), "\n"), "\x00")
		if f := strings.Fields(cmd); len(f) == 3 {
			refs = append(refs, f[2])
		}
	}
}

// ghPull is a pull request on the fake GitHub.
type ghPull struct {
	Number   int
	Title    string
	Login    string
	UserID   int64
	Labels   []string
	Head     string
	Ref      string
	Closed   bool
	Comments []string
}

type ghStatus struct {
	State       string `json:"state"`
	Context     string `json:"context"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url,omitempty"`
}

// trainGitHub answers the GitHub API calls of the GitHub forge, each only with the token of the call's
// purpose: listing pull requests with the changes token, statuses, comments and closing with the report
// token.
type trainGitHub struct {
	url    string
	tokens map[string][]string

	mu       sync.Mutex
	pulls    map[int]*ghPull
	statuses map[string][]ghStatus
	refused  []string
}

func newTrainGitHub(t *testing.T, tokens map[string][]string) *trainGitHub {
	t.Helper()

	g := &trainGitHub{tokens: tokens, pulls: map[int]*ghPull{}, statuses: map[string][]ghStatus{}}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)

	g.url = srv.URL

	return g
}

const repoAPI = "/repos/o/r/"

func (g *trainGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()

	path, ok := strings.CutPrefix(r.URL.Path, repoAPI)
	if !ok {
		g.refuse(w, http.StatusNotFound, "unexpected "+r.Method+" "+r.URL.Path)

		return
	}

	purpose := plugin.PurposeReport
	if r.Method == http.MethodGet && (path == "pulls" || strings.HasSuffix(path, "/timeline")) {
		purpose = plugin.PurposeChanges
	}

	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")

	switch purposes, known := g.tokens[token]; {
	case token == "" || !known:
		g.refuse(w, http.StatusUnauthorized, r.Method+" "+path+": Bad credentials")

		return
	case !slices.Contains(purposes, purpose):
		g.refuse(w, http.StatusForbidden, r.Method+" "+path+": Resource not accessible by personal access token")

		return
	}

	var body map[string]string
	if r.Method == http.MethodPost || r.Method == http.MethodPatch {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}
	}

	parts := strings.Split(path, "/")

	switch {
	case r.Method == http.MethodGet && path == "pulls":
		g.answer(w, g.listed(r.URL.Query().Get("base")))
	case r.Method == http.MethodGet && len(parts) == 3 && parts[0] == "commits" && parts[2] == "status":
		g.answer(w, map[string]any{"state": "pending", "statuses": g.newest(parts[1])})
	case r.Method == http.MethodPost && len(parts) == 2 && parts[0] == "statuses":
		g.statuses[parts[1]] = append(g.statuses[parts[1]], ghStatus{State: body["state"], Context: body["context"], Description: body["description"], TargetURL: body["target_url"]})

		w.WriteHeader(http.StatusCreated)
		g.answer(w, map[string]any{"id": 1})
	case r.Method == http.MethodGet && len(parts) == 3 && parts[0] == "issues" && parts[2] == "comments":
		g.answer(w, []any{})
	case r.Method == http.MethodPost && len(parts) == 3 && parts[0] == "issues" && parts[2] == "comments":
		pr := g.pull(parts[1])
		if pr == nil {
			g.refuse(w, http.StatusNotFound, "no pull request "+parts[1])

			return
		}

		pr.Comments = append(pr.Comments, body["body"])

		w.WriteHeader(http.StatusCreated)
		g.answer(w, map[string]any{"id": len(pr.Comments)})
	case r.Method == http.MethodPatch && len(parts) == 2 && parts[0] == "pulls":
		pr := g.pull(parts[1])
		if pr == nil || body["state"] != "closed" {
			g.refuse(w, http.StatusUnprocessableEntity, "PATCH "+path+": "+fmt.Sprint(body))

			return
		}

		pr.Closed = true

		g.answer(w, map[string]any{"number": pr.Number, "state": "closed"})
	default:
		g.refuse(w, http.StatusNotFound, "unexpected "+r.Method+" "+r.URL.String())
	}
}

func (g *trainGitHub) refuse(w http.ResponseWriter, code int, why string) {
	g.refused = append(g.refused, why)
	http.Error(w, why, code)
}

func (g *trainGitHub) answer(w http.ResponseWriter, v any) {
	if err := json.NewEncoder(w).Encode(v); err != nil {
		panic(err)
	}
}

func (g *trainGitHub) pull(number string) *ghPull {
	n, err := strconv.Atoi(number)
	if err != nil {
		return nil
	}

	return g.pulls[n]
}

// listed are the open pull requests into base as GitHub lists them: from the repository itself, so
// the forge admits them.
func (g *trainGitHub) listed(base string) []any {
	out := []any{}

	for _, n := range slices.Sorted(maps.Keys(g.pulls)) {
		pr := g.pulls[n]
		if pr.Closed || base != "main" {
			continue
		}

		labels := []any{}
		for _, l := range pr.Labels {
			labels = append(labels, map[string]string{"name": l})
		}

		repo := map[string]any{"id": 1, "full_name": "o/r"}
		out = append(out, map[string]any{
			"number": pr.Number, "title": pr.Title, "draft": false, "labels": labels,
			"user":       map[string]any{"login": pr.Login, "id": pr.UserID},
			"created_at": "2026-12-01T10:00:00Z", "updated_at": "2026-12-01T10:00:00Z",
			"head": map[string]any{"sha": pr.Head, "ref": pr.Ref, "repo": repo},
			"base": map[string]any{"ref": "main", "repo": repo},
		})
	}

	return out
}

// newest is a commit's newest status per context, as the combined status gives them.
func (g *trainGitHub) newest(commit string) []ghStatus {
	byContext := map[string]ghStatus{}
	for _, s := range g.statuses[commit] {
		byContext[s.Context] = s
	}

	out := []ghStatus{}
	for _, c := range slices.Sorted(maps.Keys(byContext)) {
		out = append(out, byContext[c])
	}

	return out
}

func (g *trainGitHub) status(commit, context string) ghStatus {
	g.mu.Lock()
	defer g.mu.Unlock()

	for _, s := range g.newest(commit) {
		if s.Context == context {
			return s
		}
	}

	return ghStatus{}
}

func (g *trainGitHub) pullOf(n int) ghPull {
	g.mu.Lock()
	defer g.mu.Unlock()

	return *g.pulls[n]
}

func (g *trainGitHub) refusals() []string {
	g.mu.Lock()
	defer g.mu.Unlock()

	return slices.Clone(g.refused)
}

func trainThroughConfig(split bool) string {
	github := "github: {repository: o/r, token: gh_token}"
	if split {
		github = "github:\n  repository: o/r\n  tokens: {read: read_token, changes: changes_token, report: report_token, store: store_token, land: land_token}"
	}

	return `pipeline: shop
` + github + `
suites:
  e2e:
    run_slice: ci/e2e-slice.yml
    tests: ["e2e/*.spec.ts"]
runs:
  pr:
    trigger: {pull_requests: {base: main}}
    compare: merged_target
    select: all
    suites: {e2e: {}}
  main:
    trigger: {branch: main}
    compare: last_passed
    select: all
    suites: {e2e: {}}
  train:
    trigger: {train: {run: main, size: 2, labels: [train], green: pr}}
    compare: merged_target
    select: all
    suites: {e2e: {}}
`
}

// trainThrough is a repository with a train run, on a private remote and a fake GitHub, and the
// steps of the generated pipeline that move its trains.
type trainThrough struct {
	t      *testing.T
	split  bool
	dir    string
	git    *privateRemote
	gh     *trainGitHub
	tokens map[string]string
	home   string
	cache  string
	work   string
	// trusted is the trusted keys the pipeline gives every step that runs the tool.
	trusted string
	// caches are the task caches kept between builds, by job, task and path.
	caches string
	steps  int
	// inPipeline marks the steps as a pipeline's, as the runner does: then git reads no global config,
	// so the steps reach the remote only where the system's trust store holds its certificate.
	inPipeline bool
	// dying are the slices whose batch task dies once they start, leaving no result; ran are the
	// slices the batches started.
	dying, ran []string
}

// The tokens' values, by purpose; one token serves every purpose when the config doesn't split them.
var throughTokens = map[string]string{
	plugin.PurposeRead: "read-secret", plugin.PurposeChanges: "changes-secret", plugin.PurposeReport: "report-secret",
	plugin.PurposeStore: "store-secret", plugin.PurposeLand: "land-secret",
}

const singleToken = "one-secret"

func newTrainThrough(t *testing.T, split bool) *trainThrough {
	t.Helper()

	w := &trainThrough{t: t, split: split, dir: t.TempDir(), tokens: map[string]string{}}

	reads, writes, api := map[string]bool{}, map[string][]string{}, map[string][]string{}

	if split {
		maps.Copy(w.tokens, throughTokens)

		reads[w.tokens[plugin.PurposeRead]] = true
		reads[w.tokens[plugin.PurposeStore]] = true
		reads[w.tokens[plugin.PurposeLand]] = true
		writes[w.tokens[plugin.PurposeStore]] = []string{"refs/pipelinegen/"}
		writes[w.tokens[plugin.PurposeLand]] = []string{"refs/heads/"}
		api[w.tokens[plugin.PurposeChanges]] = []string{plugin.PurposeChanges}
		api[w.tokens[plugin.PurposeReport]] = []string{plugin.PurposeReport}
	} else {
		for _, p := range append(slices.Clone(plugin.Purposes), plugin.PurposeLand) {
			w.tokens[p] = singleToken
		}

		reads[singleToken] = true
		writes[singleToken] = []string{"refs/"}
		api[singleToken] = []string{plugin.PurposeChanges, plugin.PurposeReport}
	}

	w.git = newPrivateRemote(t, filepath.Join(w.dir, "git"), reads, writes)
	w.gh = newTrainGitHub(t, api)

	// the steps' git trusts the remote's certificate as a CI image trusts GitHub's
	w.home = filepath.Join(w.dir, "home")
	writeFile(t, filepath.Join(w.home, ".gitconfig"), "[http]\n\tsslCAInfo = "+w.git.caFile+"\n")

	w.inPipeline = w.systemTrusts()
	if !w.inPipeline {
		t.Log("the system's trust store lacks the test server's certificate: the steps run unmarked as a pipeline's, so git takes it from HOME's config")
	}

	cache, err := os.UserCacheDir()
	if err != nil {
		cache = filepath.Join(w.dir, "user-cache")
	}

	w.cache = cache
	w.caches = filepath.Join(w.dir, "caches")

	cfg, err := config.Parse([]byte(trainThroughConfig(split)))
	if err != nil {
		t.Fatal(err)
	}

	blob, err := json.Marshal(cfg.Trusted())
	if err != nil {
		t.Fatal(err)
	}

	w.trusted = string(blob)

	w.work = filepath.Join(w.dir, "work")
	w.gitIn("", "clone", "-q", w.git.bare, w.work)
	w.gitIn(w.work, "checkout", "-q", "--orphan", "main")

	files := map[string]string{
		"pipelinegen.yaml":    trainThroughConfig(split),
		"ci/e2e-slice.yml":    "platform: linux\nrun: {path: ci/e2e-slice.sh}\n",
		"e2e/cart.spec.ts":    "test('cart')\n",
		"e2e/orders.spec.ts":  "test('orders')\n",
		"e2e/payment.spec.ts": "test('payment')\n",
		"app/shared.txt":      sharedText(nil),
	}
	for name, body := range files {
		writeFile(t, filepath.Join(w.work, name), body)
	}

	w.gitIn(w.work, "add", "-A")
	w.gitIn(w.work, "commit", "-q", "-m", "the shop")
	w.gitIn(w.work, "push", "-q", "origin", "HEAD:refs/heads/main")

	return w
}

// systemTrusts tells whether git with no global or system config verifies the remote's certificate: a
// machine whose trust store holds httptest's fixed certificate.
func (w *trainThrough) systemTrusts() bool {
	cmd := exec.CommandContext(w.t.Context(), "git", "-c", "http.extraHeader=Authorization: Basic "+
		base64.StdEncoding.EncodeToString([]byte("x-access-token:"+w.tokens[plugin.PurposeRead])), "ls-remote", w.git.remote())
	cmd.Dir = w.dir

	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=https")

	err := cmd.Run()

	return err == nil
}

// sharedText is a file of twenty lines, with lines changed by number: two pull requests that change
// lines far apart merge only by reading the file, as a merge of one file both sides changed does.
func sharedText(changed map[int]string) string {
	var b strings.Builder

	for i := 1; i <= 20; i++ {
		line := "line " + strconv.Itoa(i)
		if c, ok := changed[i]; ok {
			line = c
		}

		b.WriteString(line + "\n")
	}

	return b.String()
}

// gitIn is the test's own git, as a person with the repository's admin rights: by its path on disk.
func (w *trainThrough) gitIn(dir string, args ...string) string {
	w.t.Helper()

	cmd := exec.CommandContext(w.t.Context(), "git", args...)
	cmd.Dir = dir

	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=dev", "GIT_AUTHOR_EMAIL=dev@example.com", "GIT_COMMITTER_NAME=dev",
		"GIT_COMMITTER_EMAIL=dev@example.com", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")

	out, err := cmd.CombinedOutput()
	if err != nil {
		w.t.Fatalf("git %v: %v\n%s", args, err, out)
	}

	return strings.TrimSpace(string(out))
}

func (w *trainThrough) bareGit(args ...string) string {
	w.t.Helper()

	return w.gitIn("", append([]string{"--git-dir", w.git.bare}, args...)...)
}

func (w *trainThrough) tip(branch string) string {
	w.t.Helper()

	out, err := exec.CommandContext(w.t.Context(), "git", "--git-dir", w.git.bare, "rev-parse", "--verify", "-q", "refs/heads/"+branch).Output()
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(out))
}

// commitOn commits files on branch, started at from when the branch is new, and pushes it.
func (w *trainThrough) commitOn(branch, from string, files map[string]string, msg string) string {
	w.t.Helper()

	start := w.tip(branch)
	if start == "" {
		start = from
	}

	w.gitIn(w.work, "fetch", "-q", "origin")
	w.gitIn(w.work, "checkout", "-q", "-B", branch, start)

	for name, body := range files {
		writeFile(w.t, filepath.Join(w.work, name), body)
	}

	w.gitIn(w.work, "add", "-A")
	w.gitIn(w.work, "commit", "-q", "-m", msg)
	w.gitIn(w.work, "push", "-q", "origin", "HEAD:refs/heads/"+branch)

	return w.gitIn(w.work, "rev-parse", "HEAD")
}

// pr opens pull request n from its own branch: labelled for trains and green on its own run.
func (w *trainThrough) pr(n int, title, login string, head string) {
	w.t.Helper()

	w.gh.mu.Lock()
	defer w.gh.mu.Unlock()

	w.gh.pulls[n] = &ghPull{
		Number: n, Title: title, Login: login, UserID: int64(1000 + n), Labels: []string{"train"},
		Head: head, Ref: fmt.Sprintf("feature-%d", n),
	}
	w.gh.statuses[head] = append(w.gh.statuses[head], ghStatus{State: "success", Context: "pipelinegen/pr", Description: "3 slices passed"})
}

func noreply(login string, n int) string {
	return login + " <" + strconv.Itoa(1000+n) + "+" + login + "@users.noreply.github.com>"
}

// stepEnv is a tool step's environment as the runner writes it: the run, the trusted keys, the tokens
// of the purposes given, and where GitHub and its git are.
func (w *trainThrough) stepEnv(run string, purposes []string, more map[string]string) map[string]string {
	env := map[string]string{
		"HOME": w.home, "XDG_CACHE_HOME": w.cache, "TMPDIR": w.t.TempDir(),
		envGitURL: w.git.base, envAPIURL: w.gh.url, envTrusted: w.trusted, envRun: run,
	}

	if w.inPipeline {
		env[envPipelineStep] = "1"
	}

	for _, p := range purposes {
		if w.split {
			env[toolcalls.PurposeEnv(p)] = w.tokens[p]
		} else {
			env[envToken] = singleToken
		}
	}

	maps.Copy(env, more)

	return env
}

// The purposes of each kind of step: a trusted step holds them all but land, the train's step land
// too, a step that runs a change's code reads alone, and a batch's task holds none.
var (
	trustedPurposes = plugin.Purposes
	landPurposes    = append(slices.Clone(plugin.Purposes), plugin.PurposeLand)
	readPurpose     = []string{plugin.PurposeRead}
)

// call runs the tool as a step's command: a process of its own in dir, with env and nothing of the
// test's own git, token or tool settings.
func (w *trainThrough) call(dir string, env map[string]string, args ...string) (string, int) {
	w.t.Helper()

	exe, err := os.Executable()
	if err != nil {
		w.t.Fatal(err)
	}

	cmd := exec.CommandContext(w.t.Context(), exe, args...)
	cmd.Dir = dir

	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")

		switch {
		case strings.HasPrefix(name, "PIPELINEGEN_TEST_"):
		case strings.HasPrefix(name, "GIT_"), strings.HasPrefix(name, "PIPELINEGEN_"), strings.HasPrefix(name, "XDG_"),
			strings.Contains(name, "TOKEN"), name == "HOME", name == "TMPDIR":
			continue
		}

		cmd.Env = append(cmd.Env, kv)
	}

	cmd.Env = append(cmd.Env, envTestCommand+"=1")
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}

	var out bytes.Buffer

	cmd.Stdout, cmd.Stderr = &out, &out

	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			w.t.Fatal(err)
		}

		return out.String(), exit.ExitCode()
	}

	return out.String(), 0
}

// must is a call that has to pass.
func (w *trainThrough) must(dir string, env map[string]string, args ...string) string {
	w.t.Helper()

	out, code := w.call(dir, env, args...)
	if code != 0 {
		w.t.Fatalf("%v in %s: exit %d\n%s\nremote refused: %v\nGitHub refused: %v", args, dir, code, out, w.git.refusals(), w.gh.refusals())
	}

	return out
}

// task is a new task's directory, with its inputs copied in, as each task gets its own volumes.
func (w *trainThrough) task(name string, inputs map[string]string, outputs ...string) string {
	w.t.Helper()

	w.steps++
	dir := filepath.Join(w.dir, "builds", fmt.Sprintf("%03d-%s", w.steps, name))

	for to, from := range inputs {
		if err := os.CopyFS(filepath.Join(dir, to), os.DirFS(from)); err != nil {
			w.t.Fatal(err)
		}
	}

	for _, o := range outputs {
		if err := os.MkdirAll(filepath.Join(dir, o), 0o750); err != nil {
			w.t.Fatal(err)
		}
	}

	return dir
}

// withCache runs f with the task cache key holds at path in dir, and keeps it for the next build.
func (w *trainThrough) withCache(key, dir, path string, f func()) {
	w.t.Helper()

	kept, in := filepath.Join(w.caches, key), filepath.Join(dir, path)

	if err := os.MkdirAll(kept, 0o750); err != nil {
		w.t.Fatal(err)
	}

	if err := os.Rename(kept, in); err != nil {
		w.t.Fatal(err)
	}

	defer func() {
		if err := os.Rename(in, kept); err != nil {
			w.t.Fatal(err)
		}
	}()

	f()
}

// checkout is the git resource's checkout of main: cloned from the private remote at its tip.
func (w *trainThrough) checkout(dir string) {
	w.t.Helper()

	w.gitIn("", "clone", "-q", "--branch", "main", w.git.bare, dir)
	w.gitIn(dir, "remote", "set-url", "origin", w.git.remote())
}

func (w *trainThrough) exists(p string) bool {
	_, err := os.Stat(p)

	return err == nil
}

func dirsIn(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	var out []string

	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			out = append(out, e.Name())
		}
	}

	return out
}

// sweep is the train run's sweep job: its train task, and with its gate open its plan and write tasks.
// It returns the hand-offs the write task put, as the mock resource's versions.
func (w *trainThrough) sweep() (string, []string) {
	w.t.Helper()

	config := filepath.Join(w.dir, "config-"+strconv.Itoa(w.steps))
	w.checkout(config)

	trainTask := w.task("train", map[string]string{"config": config}, "sweep", "gate")

	var log string

	w.withCache("sweep/train/write-cache", trainTask, "write-cache", func() {
		log = w.must(trainTask, w.stepEnv("train", landPurposes, nil), "train", "--run", "train", "--root", "config", "--out", "sweep")
	})

	if !w.exists(filepath.Join(trainTask, "sweep", "plan")) && !w.exists(filepath.Join(trainTask, "sweep", "handoff")) {
		return log, nil
	}

	plan := w.task("plan", map[string]string{"sweep": filepath.Join(trainTask, "sweep"), "base": config}, "plans")

	w.withCache("sweep/plan/plan-cache", plan, "plan-cache", func() {
		for _, c := range dirsIn(filepath.Join(plan, "sweep", "plan")) {
			w.rename(plan, filepath.Join("sweep", "plan", c), filepath.Join("sweep", "head"))

			out, code := w.call(plan, w.stepEnv("train", readPurpose, nil), "plan", "--run", "train", "--trigger", "sweep/head",
				"--root", "sweep/head", "--cache", "plan-cache", "--out", "plans/head")
			log += out

			if code != 0 {
				w.t.Fatalf("the sweep's plan of %s: exit %d\n%s\nremote refused: %v", c, code, log, w.git.refusals())
			}

			w.rename(plan, filepath.Join("plans", "head"), filepath.Join("plans", c))
			w.remove(plan, filepath.Join("sweep", "head"))
		}
	})

	write := w.task("write", map[string]string{
		"sweep": filepath.Join(trainTask, "sweep"), "plans": filepath.Join(plan, "plans"), "config": config,
	}, "handoffs")

	var list []string

	w.withCache("sweep/write/write-cache", write, "write-cache", func() {
		// a train's candidates to hand on again go as listed
		for _, c := range dirsIn(filepath.Join(write, "sweep", "handoff")) {
			w.copyRun(write, filepath.Join("sweep", "handoff", c), filepath.Join("handoffs", ".again", c))
		}

		for _, c := range dirsIn(filepath.Join(write, "plans")) {
			w.rename(write, filepath.Join("sweep", "plan", c), filepath.Join("sweep", "head"))
			w.rename(write, filepath.Join("plans", c), filepath.Join("plans", "head"))
			w.remove(write, filepath.Join("handoffs", ".gate"))

			out, code := w.call(write, w.stepEnv("train", trustedPurposes, nil), "plan", "--run", "train", "--trigger", "sweep/head",
				"--root", "sweep/head", "--cache", "write-cache", "--from", "plans/head", "--gate", "handoffs/.gate")
			log += out

			gate, _ := os.ReadFile(filepath.Join(write, "handoffs", ".gate", "gate.json")) //nolint:errcheck // no gate is a shut one

			switch {
			case code != 0:
				w.t.Fatalf("the sweep's write of %s: exit %d\n%s\nremote refused: %v\nGitHub refused: %v", c, code, log, w.git.refusals(), w.gh.refusals())
			case strings.Contains(string(gate), `"1"`):
				w.copyRun(write, filepath.Join("sweep", "head"), filepath.Join("handoffs", c))
				list = append(list, c)
			}

			w.remove(write, filepath.Join("sweep", "head"))
			w.remove(write, filepath.Join("plans", "head"))
		}

		w.remove(write, filepath.Join("handoffs", ".gate"))

		for _, c := range dirsIn(filepath.Join(write, "handoffs", ".again")) {
			w.rename(write, filepath.Join("handoffs", ".again", c), filepath.Join("handoffs", c))
			list = append(list, c)
		}
	})

	// the put's mock version is each hand-off's run.json
	var versions []string

	for _, c := range list {
		data, err := os.ReadFile(filepath.Join(write, "handoffs", c, "run.json"))
		if err != nil {
			w.t.Fatal(err)
		}

		versions = append(versions, string(data))
	}

	return log, versions
}

func (w *trainThrough) rename(dir, from, to string) {
	w.t.Helper()

	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, to)), 0o750); err != nil {
		w.t.Fatal(err)
	}

	if err := os.Rename(filepath.Join(dir, from), filepath.Join(dir, to)); err != nil {
		w.t.Fatal(err)
	}
}

func (w *trainThrough) remove(dir, p string) {
	w.t.Helper()

	if err := os.RemoveAll(filepath.Join(dir, p)); err != nil {
		w.t.Fatal(err)
	}
}

// copyRun hands on a change as the runner's handoffRun does: its run.json alone.
func (w *trainThrough) copyRun(dir, from, to string) {
	w.t.Helper()

	data, err := os.ReadFile(filepath.Join(dir, from, "run.json"))
	if err != nil {
		w.t.Fatal(err)
	}

	writeFile(w.t, filepath.Join(dir, to, "run.json"), string(data))
}

// fromHandOff is a forge or train run's suite trigger: the trigger task copies the mock version into
// run.json.
func fromHandOff(version string) func(*trainThrough, string) {
	return func(w *trainThrough, dir string) {
		writeFile(w.t, filepath.Join(dir, "run.json"), version)
	}
}

// fromMain is a branch run's suite trigger: the git resource's checkout of the branch.
func fromMain(w *trainThrough, dir string) { w.checkout(dir) }

// suite is one build of a suite job: its start task, each batch's task and end, and the job's ensure.
// failing names the slices whose tests fail. It returns the build's log and whether the start's gate
// opened.
func (w *trainThrough) suite(run, suite string, trigger func(*trainThrough, string), failing ...string) (string, bool) {
	w.t.Helper()

	src := filepath.Join(w.dir, "trigger-"+strconv.Itoa(w.steps))
	trigger(w, src)

	jobURL := map[string]string{envSuite: suite}
	if w.inPipeline {
		jobURL[envJobURL] = "https://ci.example/teams/main/pipelines/shop/jobs/" + run + "-" + suite
	}

	startEnv := w.stepEnv(run, trustedPurposes, map[string]string{"PIPELINEGEN_TRIGGER": "trigger", "PIPELINEGEN_CLAIMS": "true"})
	maps.Copy(startEnv, jobURL)

	start := w.task("start", map[string]string{"trigger": src}, "tools", "source", "gate", "batches", "bookkeeping")

	var log strings.Builder

	log.WriteString(w.must(start, startEnv, "tree", "--run", run, "--suite", suite, "--trigger", "trigger", "--out", "source", "--gate", "gate", "--batches", "batches"))

	gate, _ := os.ReadFile(filepath.Join(start, "gate", "gate.json")) //nolint:errcheck // no gate is a shut one
	opened := strings.Contains(string(gate), `"1"`)

	if opened {
		log.WriteString(w.must(start, startEnv, "slice", "bookkeeping-files", "--root", "source", "--out", "bookkeeping"))
		log.WriteString(w.must(start, startEnv, "batches", "--run", run, "--suite", suite, "--trigger", "trigger", "--out", "batches", "--root", "source"))

		var batches []string
		if err := json.Unmarshal([]byte(readFile(w.t, filepath.Join(start, "batches", "batches.json"))), &batches); err != nil {
			w.t.Fatal(err)
		}

		for _, b := range batches {
			log.WriteString(w.batch(run, b, start, jobURL, failing))
		}
	}

	end := w.task("end", map[string]string{"trigger": filepath.Join(start, "trigger"), "batches": filepath.Join(start, "batches")})
	endEnv := w.stepEnv(run, trustedPurposes, map[string]string{"PIPELINEGEN_TRIGGER": "trigger"})
	maps.Copy(endEnv, jobURL)

	out, code := w.call(end, endEnv, "report", "suite", "--root", "trigger", "--batches", "batches")
	log.WriteString(out)

	// the end exits 1 for a suite that didn't pass; any other failure would leave its round open
	if code != 0 && (code != 1 || len(failing)+len(w.dying) == 0) {
		w.t.Fatalf("the suite's end: exit %d\n%s\nremote refused: %v\nGitHub refused: %v", code, log.String(), w.git.refusals(), w.gh.refusals())
	}

	return log.String(), opened
}

// batch is one batch's task, which holds no token and runs the slices' tests, and its end.
func (w *trainThrough) batch(run, n, start string, jobURL map[string]string, failing []string) string {
	w.t.Helper()

	task := w.task("batch-"+n, map[string]string{
		"source": filepath.Join(start, "source"), "batches": filepath.Join(start, "batches"),
	}, "result", "coverage")

	env := map[string]string{
		"HOME": w.home, "TMPDIR": w.t.TempDir(), envRun: run, envBatch: n, "PIPELINEGEN_RECORD": "false",
		"PIPELINEGEN_RUN_FILE": "batches/run.json",
	}
	maps.Copy(env, jobURL)

	var slicesOf []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(readFile(w.t, filepath.Join(task, "batches", n, "slices.json"))), &slicesOf); err != nil {
		w.t.Fatal(err)
	}

	var log strings.Builder

	for _, s := range slicesOf {
		out, code := w.call(task, env, "slice", "start", s.Name, "--root", "source")
		if code != 0 {
			w.t.Fatalf("slice start %s: exit %d\n%s", s.Name, code, out)
		}

		w.ran = append(w.ran, s.Name)

		if slices.Contains(w.dying, s.Name) {
			break
		}

		writeFile(w.t, filepath.Join(task, "result", s.Name+".json"), fmt.Sprintf(`{"passed": %v}`, !slices.Contains(failing, s.Name)))

		out, _ = w.call(task, env, "slice", "end", s.Name, "--root", "source")
		log.WriteString(out)
	}

	end := w.task("batch-end-"+n, map[string]string{
		"bookkeeping": filepath.Join(start, "bookkeeping"), "trigger": filepath.Join(start, "trigger"),
		"batches": filepath.Join(start, "batches"), "result": filepath.Join(task, "result"),
	})
	endEnv := w.stepEnv(run, trustedPurposes, map[string]string{envBatch: n, "PIPELINEGEN_TRIGGER": "trigger"})
	maps.Copy(endEnv, jobURL)

	out, code := w.call(end, endEnv, "report", "batch-end", "--batch", n, "--result", "result", "--root", "bookkeeping")
	log.WriteString(out)

	if code != 0 && (code != 1 || len(failing)+len(w.dying) == 0) {
		w.t.Fatalf("batch %s's end: exit %d\n%s\nremote refused: %v\nGitHub refused: %v", n, code, log.String(), w.git.refusals(), w.gh.refusals())
	}

	return log.String()
}

// mainRan runs the branch run on main's tip through its planning job and suite job, so a train that
// grows from it is promoted to it.
func (w *trainThrough) mainRan() {
	w.t.Helper()

	src := filepath.Join(w.dir, "main-"+strconv.Itoa(w.steps))
	w.checkout(src)

	plan := w.task("plan-main", map[string]string{"trigger": src}, "handoff")
	env := w.stepEnv("main", trustedPurposes, map[string]string{"PIPELINEGEN_TRIGGER": "trigger"})

	w.withCache("plan-main/plan/plan-cache", plan, "plan-cache", func() {
		w.must(plan, env, "plan", "--run", "main", "--trigger", "trigger", "--root", "trigger", "--cache", "plan-cache", "--gate", "handoff")
	})

	if log, opened := w.suite("main", "e2e", fromMain); !opened {
		w.t.Fatalf("main's suite ran nothing:\n%s", log)
	}

	if s := w.gh.status(w.tip("main"), "pipelinegen/main"); s.State != "success" {
		w.t.Fatalf("main's run at its tip: %+v", s)
	}
}

func (w *trainThrough) state() train.State {
	w.t.Helper()

	var st train.State
	if err := json.Unmarshal([]byte(w.bareGit("show", train.StateRef("train")+":train.json")), &st); err != nil {
		w.t.Fatal(err)
	}

	return st
}

// candidateRuns hands a candidate to its suite and runs it, as the suite job does for each hand-off.
func (w *trainThrough) candidateRuns(versions []string, failing ...string) string {
	w.t.Helper()

	if len(versions) != 1 {
		w.t.Fatalf("the sweep put %d hand-offs, not one: %v", len(versions), versions)
	}

	log, opened := w.suite("train", "e2e", fromHandOff(versions[0]), failing...)
	if !opened {
		w.t.Fatalf("the candidate's suite ran nothing:\n%s", log)
	}

	return log
}

func (w *trainThrough) noRefusals() {
	w.t.Helper()

	if r := w.git.refusals(); len(r) > 0 {
		w.t.Errorf("the remote refused: %v", r)
	}

	if r := w.gh.refusals(); len(r) > 0 {
		w.t.Errorf("GitHub refused: %v", r)
	}
}

func TestATrainLandsThroughThePipelinesCalls(t *testing.T) {
	t.Parallel()

	for _, split := range []bool{true, false} {
		t.Run(map[bool]string{true: "a token per purpose", false: "one token"}[split], func(t *testing.T) {
			t.Parallel()

			trainLandsThroughCalls(t, split)
		})
	}
}

func trainLandsThroughCalls(t *testing.T, split bool) {
	t.Helper()

	w := newTrainThrough(t, split)
	base := w.tip("main")
	w.mainRan()

	// two pull requests that change one file far apart: the merge reads its blobs
	w.commitOn("feature-1", base, map[string]string{"app/shared.txt": sharedText(map[int]string{2: "cart total"})}, "wip")
	head1 := w.commitOn("feature-1", base, map[string]string{"e2e/cart.spec.ts": "test('cart total')\n"}, "the test")
	head2 := w.commitOn("feature-2", base, map[string]string{"app/shared.txt": sharedText(map[int]string{19: "orders listed"})}, "orders")

	w.pr(1, "feat(cart): show the total", "alice", head1)
	w.pr(2, "fix(orders): list them", "bob", head2)

	// a step that lacks the token it needs fails and changes nothing
	if split {
		config := filepath.Join(w.dir, "config-no-land")
		w.checkout(config)

		noLand := w.task("train-no-land", map[string]string{"config": config}, "sweep", "gate")
		if out, code := w.call(noLand, w.stepEnv("train", trustedPurposes, nil), "train", "--run", "train", "--root", "config", "--out", "sweep"); code == 0 {
			t.Fatalf("a train step without the land token passed:\n%s", out)
		}

		if refs := w.bareGit("for-each-ref", "refs/heads/pipelinegen/", train.StateRef("train")); refs != "" {
			t.Fatalf("a train step without the land token left %s", refs)
		}

		w.git.mu.Lock()
		w.git.refused = nil
		w.git.mu.Unlock()
	}

	log, versions := w.sweep()

	st := w.state()
	c := st.Train

	if c == nil || c.N != 1 || c.Try != 1 || c.Base != base || len(c.Members) != 2 || c.Members[0].Number != 1 || c.Members[1].Number != 2 {
		t.Fatalf("a train of both: %+v\n%s", c, log)
	}

	if w.tip(c.Branch) != c.Commit {
		t.Fatalf("the candidate's branch %s isn't at %s", c.Branch, c.Commit)
	}

	var handed struct {
		Run    string `json:"run"`
		Commit string `json:"commit"`
	}
	if err := json.Unmarshal([]byte(versions[0]), &handed); err != nil || handed.Run != "train" || handed.Commit != c.Commit {
		t.Fatalf("the hand-off: %+v %v %v", handed, err, versions)
	}

	// a step that runs the candidate's code without the read token can't fetch it
	if split {
		noRead := w.task("start-no-read", nil, "source", "gate", "batches")
		writeFile(t, filepath.Join(noRead, "trigger", "run.json"), versions[0])

		env := w.stepEnv("train", []string{plugin.PurposeStore, plugin.PurposeReport, plugin.PurposeChanges}, map[string]string{envSuite: "e2e", "PIPELINEGEN_TRIGGER": "trigger"})
		if out, code := w.call(noRead, env, "tree", "--run", "train", "--suite", "e2e", "--trigger", "trigger", "--out", "source", "--gate", "gate"); code == 0 {
			t.Fatalf("a checkout of the candidate without the read token passed:\n%s", out)
		}

		w.git.mu.Lock()
		w.git.refused = nil
		w.git.mu.Unlock()
	}

	log += w.candidateRuns(versions)

	if s := w.gh.status(c.Commit, "pipelinegen/train"); s.State != "success" {
		t.Fatalf("the candidate's run: %+v\n%s", s, log)
	}

	log2, more := w.sweep()
	if len(more) != 0 {
		t.Fatalf("a landing step handed on %v\n%s", more, log2)
	}

	if got := w.tip("main"); got != c.Commit {
		t.Fatalf("main is at %s, not the candidate %s\n%s", got, c.Commit, log2)
	}

	commits := w.bareGit("log", "--format=%an <%ae>|%s|%b", base+"..main")
	want := noreply("bob", 2) + "|fix(orders): list them|\n" + noreply("alice", 1) + "|feat(cart): show the total|"

	if commits != want {
		t.Errorf("main's new commits:\n%s\nwant\n%s", commits, want)
	}

	if got := w.bareGit("show", "main:app/shared.txt"); got != strings.TrimSpace(sharedText(map[int]string{2: "cart total", 19: "orders listed"})) {
		t.Errorf("the landed file:\n%s", got)
	}

	if refs := w.bareGit("for-each-ref", "--format=%(refname)", "refs/heads/"); refs != "refs/heads/main" {
		t.Errorf("branches left: %s", refs)
	}

	for _, n := range []int{1, 2} {
		if pr := w.gh.pullOf(n); !pr.Closed || len(pr.Comments) != 1 || !strings.Contains(pr.Comments[0], "by train 1") {
			t.Errorf("pull request %d: closed %v, comments %q", n, pr.Closed, pr.Comments)
		}
	}

	if st := w.state(); st.Train != nil || st.Next != 2 {
		t.Errorf("the train ended: %+v", st)
	}

	if s := w.gh.status(c.Commit, "pipelinegen/main"); s.State != "success" || !strings.HasPrefix(s.Description, "train 1: ") {
		t.Errorf("main's status on the landed commit, promoted from the train: %+v\n%s", s, log2)
	}

	// the push starts main's build of each landed commit: the one below the tip runs nothing and posts
	// nothing, as the train tested it with the tip
	below := c.Members[0].Commit
	if below == c.Commit || w.bareGit("rev-parse", "main~1") != below {
		t.Fatalf("the commit below the tip: %s, main~1 %s", below, w.bareGit("rev-parse", "main~1"))
	}

	src := filepath.Join(w.dir, "main-below")
	w.checkout(src)
	w.gitIn(src, "checkout", "-q", "--detach", below)

	planBelow := w.task("plan-main-below", map[string]string{"trigger": src}, "handoff")
	out := w.must(planBelow, w.stepEnv("main", trustedPurposes, map[string]string{"PIPELINEGEN_TRIGGER": "trigger"}),
		"plan", "--run", "main", "--trigger", "trigger", "--root", "trigger", "--cache", "plan-cache", "--gate", "handoff")

	if !strings.Contains(out, "landed in train 1 with "+c.Commit[:12]+": not run") || readText(t, filepath.Join(planBelow, "handoff", "gate.json")) != "[]\n" {
		t.Errorf("main's build of the commit below the tip:\n%s", out)
	}

	if s := w.gh.status(below, "pipelinegen/main"); s.State != "" {
		t.Errorf("main's status on the commit below the tip: %+v", s)
	}

	// the next step finds nothing to land
	if log3, more := w.sweep(); len(more) != 0 || !strings.Contains(log3, "no pull request is ready to land") {
		t.Errorf("an idle train: %v\n%s", more, log3)
	}

	w.noRefusals()
}

// A red candidate of two is tried again with the first: with every slice selected the failure points
// at neither pull request. The first then lands alone, and the second goes in the next train.
func TestARedTrainTriesAgainThroughThePipelinesCalls(t *testing.T) {
	t.Parallel()

	w := newTrainThrough(t, true)
	base := w.tip("main")
	w.mainRan()

	head1 := w.commitOn("feature-1", base, map[string]string{"app/shared.txt": sharedText(map[int]string{2: "cart total"})}, "cart")
	head2 := w.commitOn("feature-2", base, map[string]string{"app/shared.txt": sharedText(map[int]string{19: "orders listed"})}, "orders")

	w.pr(1, "feat(cart): show the total", "alice", head1)
	w.pr(2, "fix(orders): list them", "bob", head2)

	_, versions := w.sweep()
	first := w.state().Train

	if log := w.candidateRuns(versions, "e2e/orders.spec.ts"); w.gh.status(first.Commit, "pipelinegen/train").State != "failure" {
		t.Fatalf("a failed slice leaves the candidate red:\n%s", log)
	}

	log, versions := w.sweep()

	second := w.state().Train
	if second == nil || second.N != 1 || second.Try != 2 || len(second.Members) != 1 || second.Members[0].Number != 1 || second.Base != base {
		t.Fatalf("the red train of two tries the first again: %+v\n%s", second, log)
	}

	if !strings.Contains(log, "the first 1 go again") {
		t.Errorf("why it tried again:\n%s", log)
	}

	if w.exists(filepath.Join(w.git.bare, "refs", "heads", first.Branch)) || w.tip(first.Branch) != "" {
		t.Errorf("the red try's branch %s stays", first.Branch)
	}

	w.candidateRuns(versions)

	log, _ = w.sweep()
	if w.tip("main") != second.Commit {
		t.Fatalf("the second try didn't land:\n%s", log)
	}

	if !w.gh.pullOf(1).Closed || w.gh.pullOf(2).Closed {
		t.Errorf("closed: #1 %v, #2 %v", w.gh.pullOf(1).Closed, w.gh.pullOf(2).Closed)
	}

	if st := w.state(); len(st.Left) != 0 {
		t.Errorf("a pull request was left: %v", st.Left)
	}

	// the next train takes the second, onto the landed tip
	log, _ = w.sweep()

	if c := w.state().Train; c == nil || c.N != 2 || c.Base != second.Commit || len(c.Members) != 1 || c.Members[0].Number != 2 {
		t.Errorf("the next train: %+v\n%s", c, log)
	}

	w.noRefusals()
}

// A pull request that conflicts with main is left at its head, told to merge the branch, and the
// rest lands.
func TestATrainLeavesAConflictThroughThePipelinesCalls(t *testing.T) {
	t.Parallel()

	w := newTrainThrough(t, true)
	base := w.tip("main")

	head1 := w.commitOn("feature-1", base, map[string]string{"app/shared.txt": sharedText(map[int]string{5: "coupons, the old way"})}, "coupons")

	w.commitOn("main", base, map[string]string{"app/shared.txt": sharedText(map[int]string{5: "coupons, the new way"})}, "coupons on main")
	moved := w.tip("main")
	w.mainRan()

	head2 := w.commitOn("feature-2", moved, map[string]string{"app/shared.txt": sharedText(map[int]string{5: "coupons, the new way", 19: "orders listed"})}, "orders")

	w.pr(1, "feat(coupons): the old way", "alice", head1)
	w.pr(2, "fix(orders): list them", "bob", head2)

	log, versions := w.sweep()

	st := w.state()
	if why := st.Left["pr-1@"+head1]; !strings.Contains(why, "merge the branch into it") {
		t.Fatalf("the conflict is left: %q\n%s", why, log)
	}

	if s := w.gh.status(head1, "pipelinegen/train"); s.State != "failure" || !strings.Contains(s.Description, "merge the branch into it") {
		t.Errorf("the left pull request's status: %+v", s)
	}

	if c := st.Train; c == nil || len(c.Members) != 1 || c.Members[0].Number != 2 {
		t.Fatalf("the rest goes: %+v\n%s", c, log)
	}

	w.candidateRuns(versions)

	log, _ = w.sweep()
	if w.tip("main") != st.Train.Commit {
		t.Fatalf("the rest didn't land:\n%s", log)
	}

	if got := w.bareGit("log", "--format=%an <%ae>|%s", moved+"..main"); got != noreply("bob", 2)+"|fix(orders): list them" {
		t.Errorf("main's new commits: %s", got)
	}

	if w.gh.pullOf(1).Closed || !w.gh.pullOf(2).Closed {
		t.Errorf("closed: #1 %v, #2 %v", w.gh.pullOf(1).Closed, w.gh.pullOf(2).Closed)
	}

	// a later step leaves it until it is pushed again
	if log, more := w.sweep(); len(more) != 0 || w.state().Train != nil {
		t.Errorf("the left pull request was taken again: %v\n%s", more, log)
	}

	w.noRefusals()
}

// A batch whose task died leaves its slice without a result: the candidate's run errored and no test
// failed, so the train hands it to its suites again, whose second build runs only what didn't pass,
// and it lands.
func TestATrainHandsAnErroredRunOnAgainThroughThePipelinesCalls(t *testing.T) {
	t.Parallel()

	w := newTrainThrough(t, true)
	base := w.tip("main")
	w.mainRan()

	head := w.commitOn("feature-1", base, map[string]string{"app/shared.txt": sharedText(map[int]string{2: "cart total"})}, "cart")
	w.pr(1, "feat(cart): show the total", "alice", head)

	_, versions := w.sweep()
	c := w.state().Train

	w.dying = []string{"e2e/orders.spec.ts"}
	log := w.candidateRuns(versions)
	w.dying = nil

	if s := w.gh.status(c.Commit, "pipelinegen/train"); s.State != "error" {
		t.Fatalf("a batch that died leaves the run errored: %+v\n%s", s, log)
	}

	log, again := w.sweep()

	st := w.state().Train
	if st == nil || st.Try != 1 || st.Times != 2 || st.Commit != c.Commit || len(again) != 1 || !strings.Contains(log, "handed on again") {
		t.Fatalf("an errored candidate is handed on again: %+v %v\n%s", st, again, log)
	}

	w.ran = nil
	log = w.candidateRuns(again)

	if !slices.Equal(w.ran, []string{"e2e/orders.spec.ts"}) {
		t.Errorf("the second build ran %v, not only the slice without a result\n%s", w.ran, log)
	}

	if s := w.gh.status(c.Commit, "pipelinegen/train"); s.State != "success" {
		t.Fatalf("the second build passed the run: %+v\n%s", s, log)
	}

	log, _ = w.sweep()
	if w.tip("main") != c.Commit || !w.gh.pullOf(1).Closed {
		t.Fatalf("the candidate didn't land:\n%s", log)
	}

	w.noRefusals()
}
