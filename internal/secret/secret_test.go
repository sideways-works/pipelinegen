package secret

import (
	"slices"
	"strings"
	"testing"
)

func TestEnvironments(t *testing.T) {
	t.Setenv("GIT_TRACE_CURL", "1")
	t.Setenv("GITHUB_TOKEN", "a-token-value")
	t.Setenv("PIPELINEGEN_GIT_URL", "https://example.invalid")
	t.Setenv("GOPROXY", "https://user:pass@proxy.invalid")
	t.Setenv("GOMODCACHE", "/inherited")
	t.Setenv("GOFLAGS", "-mod=vendor")

	if slices.ContainsFunc(GitEnv(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_TRACE") }) {
		t.Error("git keeps GIT_TRACE_CURL")
	}

	env := PluginEnv(map[string]string{"GOMODCACHE": "/cache/mod"})
	for _, kv := range env {
		for _, bad := range []string{"GITHUB_TOKEN=", "PIPELINEGEN_", "GOPROXY=https", "GIT_", "GOMODCACHE=/inherited", "GOFLAGS"} {
			if strings.HasPrefix(kv, bad) {
				t.Errorf("a plugin gets %s", kv)
			}
		}
	}

	for _, want := range []string{"GOMODCACHE=/cache/mod", "GOPROXY=off"} {
		if !slices.Contains(env, want) {
			t.Errorf("a plugin lacks %s", want)
		}
	}
}

func TestFillEnv(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "a-token-value")
	t.Setenv("NPM_TOKEN", "another-token-value")
	t.Setenv("DEPLOY_KEY", "a-key-value")
	t.Setenv("PIPELINEGEN_GIT_URL", "https://example.invalid")
	t.Setenv("GOPROXY", "https://proxy.example.test")
	t.Setenv("GOPRIVATE", "git.example.test/*")
	t.Setenv("GOMODCACHE", "/inherited")

	env := FillEnv(map[string]string{"GOMODCACHE": "/cache/mod"})

	for _, kv := range env {
		for _, bad := range []string{"GITHUB_TOKEN=", "NPM_TOKEN=", "DEPLOY_KEY=", "PIPELINEGEN_", "GOMODCACHE=/inherited"} {
			if strings.HasPrefix(kv, bad) {
				t.Errorf("a fill gets %s", kv)
			}
		}
	}

	for _, want := range []string{"GOMODCACHE=/cache/mod", "GOPROXY=https://proxy.example.test", "GOPRIVATE=git.example.test/*"} {
		if !slices.Contains(env, want) {
			t.Errorf("a fill lacks %s", want)
		}
	}
}

func TestNoSSHKeyReachesAPluginOrAFill(t *testing.T) {
	t.Setenv("PIPELINEGEN_SSH_KEY_READ", "-----BEGIN OPENSSH PRIVATE KEY----- read")
	t.Setenv("PIPELINEGEN_SSH_KEY_STORE", "-----BEGIN OPENSSH PRIVATE KEY----- store")
	t.Setenv("GIT_SSH_COMMAND", "ssh -i /tmp/pipelinegen-ssh-1/store/key")

	for name, env := range map[string][]string{"plugin": PluginEnv(nil), "fill": FillEnv(nil)} {
		for _, kv := range env {
			if strings.HasPrefix(kv, "PIPELINEGEN_SSH_KEY") || strings.HasPrefix(kv, "GIT_SSH_COMMAND=") {
				t.Errorf("a %s gets %s", name, kv)
			}
		}
	}
}

func TestACredentialIsMaskedByItsShape(t *testing.T) {
	gh, long := "ghp_"+strings.Repeat("aB3", 12), strings.Repeat("abcd0123", 3)

	for _, c := range []struct{ in, want string }{
		{"npm error Bearer " + gh + "\nnpm error  is not a legal HTTP header value", "npm error Bearer ***\nnpm error  is not a legal HTTP header value"},
		{"token: " + gh + ".", "token: ***."},
		{"Authorization: Bearer " + long, "Authorization: Bearer ***"},
		{"Authorization: token " + long, "Authorization: token ***"},
		{"fatal: https://x-access-token:" + long + "@github.com", "fatal: https://x-access-token:***@github.com"},
		{"github_pat_" + strings.Repeat("A1_", 12) + " leaked", "*** leaked"},
		{"a bearer token is read from a file", "a bearer token is read from a file"},
		{"https://github.com/sideways-works/pipelinegen", "https://github.com/sideways-works/pipelinegen"},
	} {
		if got := Redact(c.in); got != c.want {
			t.Errorf("Redact(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
