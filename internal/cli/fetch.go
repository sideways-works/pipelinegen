package cli

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"slices"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/runs"
	"github.com/sideways-works/pipelinegen/internal/toolcalls"
	"github.com/sideways-works/pipelinegen/plugin"
)

const schemeHTTPS = "https"

// What piperun tells every step of the commit its build is of, and of the base a change is merged into.
const (
	envPiperunCommit = "PIPERUN_COMMIT"
	envPiperunBaseAt = "PIPERUN_CHANGE_BASE_SHA"
)

// fetchTrigger makes the trigger the step's own repository of the build's commit, fetched from the
// remote the runner names, for a step with no checkout: piperun's pinned jobs hold writing secrets and
// only what other jobs handed them, never the change's checkout. Only the config is checked out; the
// files a step reads besides are checked out once the config names them (fetchRead).
func fetchTrigger(ctx context.Context, remote, dir string) error {
	commit := os.Getenv(envPiperunCommit)
	if commit == "" {
		return fmt.Errorf("%w: --fetch takes the commit from %s, which is unset", errUsage, envPiperunCommit)
	}

	u, err := url.Parse(remote)
	if err != nil || u.Scheme != schemeHTTPS && u.Scheme != "file" || u.User != nil {
		return fmt.Errorf("%w: --fetch takes an https remote with no user in it", errUsage)
	}

	return runs.FetchChange(ctx, dir, remote, []string{commit, os.Getenv(envPiperunBaseAt)}, []string{config.FileName}, fetchAuth(remote))
}

// fetchAuth is the read token for the remote, before any config says which variable holds it: the
// read purpose's own, else the one token, and only for the trusted git host.
func fetchAuth(remote string) runs.Auth {
	u, err := url.Parse(remote)
	if err != nil || u.Scheme != schemeHTTPS || !onTrustedHost(remote) {
		return runs.Auth{}
	}

	token := os.Getenv(toolcalls.PurposeEnv(plugin.PurposeRead))
	if token == "" {
		token = os.Getenv(envToken)
	}

	return runs.Auth{Scope: u.Scheme + "://" + u.Host + "/", Token: token}
}

// fetchRead checks out the files of the fetched trigger that steps read besides the config: the
// suites' durations.
func fetchRead(ctx context.Context, cfg *config.Config, dir string) error {
	var paths []string

	for _, s := range cfg.Suites {
		if s.Durations != "" && !slices.Contains(paths, s.Durations) {
			paths = append(paths, s.Durations)
		}
	}

	slices.Sort(paths)

	if err := runs.Materialize(ctx, dir, paths); err != nil {
		return fmt.Errorf("fetch: %w", err)
	}

	return nil
}
