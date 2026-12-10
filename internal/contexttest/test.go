// Package contexttest is the deterministic, zero-LLM test suite of a
// repository's context files. Run audits the target (contextaudit: error
// findings fail, advisory warnings do not), validates the repository's
// .agents/context-evals/evals.json with its targets, fixtures and code
// graders (contextstd.ValidateRepoEvals), and executes the bundled test
// scripts (.agents/context-evals/scripts/test_* and
// .agents/context-evals/tests/test_*) under a scrubbed environment, a timeout
// and process-group teardown. Scripts auto-run only for Shachar-owned
// repositories; a standalone repository's scripts run only when
// Options.RunScripts is set. A single-file target is audited only. It never
// calls a model or touches the network.
package contexttest

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/tehomio/lotan/internal/contextaudit"
	"github.com/tehomio/lotan/internal/contextlint"
	"github.com/tehomio/lotan/internal/contextstd"
)

// DefaultTimeout bounds each bundled script when Options.Timeout is unset.
const DefaultTimeout = 60 * time.Second

// Options configures a test run.
type Options struct {
	// Standards and StandardsPath select the audit standards, as in
	// contextaudit.Options.
	Standards     *contextstd.Standards
	StandardsPath string
	// RunScripts also executes the bundled scripts of standalone (untrusted)
	// repositories. Shachar-owned repositories always run theirs.
	RunScripts bool
	// Timeout bounds each script; zero means DefaultTimeout.
	Timeout time.Duration
}

// Skip reasons reported for a script that did not run.
const (
	reasonUntrusted = "standalone repository: pass --run-scripts to execute"
	reasonStatic    = "audit or evals checks failed"
)

// Run tests target, resolved as contextlint.Lint resolves it: a repository
// root or one context file. A target that cannot be resolved, or standards
// that cannot be loaded, is an error, not a failure.
func Run(target string, opts Options) (Report, error) {
	aud, err := contextaudit.Audit(target, contextaudit.Options{Standards: opts.Standards, StandardsPath: opts.StandardsPath})
	if err != nil {
		return Report{}, err
	}
	lint, err := contextlint.Lint(target)
	if err != nil {
		return Report{}, fmt.Errorf("context test: %w", err)
	}
	r := Report{Kind: lint.Kind, Audit: aud}
	if lint.Kind != contextlint.ReportRepository {
		return r, nil // a single file has no evals or scripts of its own
	}
	root, err := os.OpenRoot(lint.Root)
	if err != nil {
		return Report{}, fmt.Errorf("context test: %w", err)
	}
	defer func() { _ = root.Close() }()

	ev, problems, err := contextstd.ValidateRepoEvals(root)
	switch {
	case errors.Is(err, contextstd.ErrNoEvals):
	case err != nil:
		return Report{}, fmt.Errorf("context test: %w", err)
	default:
		r.Evals = &EvalsResult{Path: contextstd.EvalsDir + "/" + contextstd.EvalsFile, Problems: problems}
		if ev != nil {
			r.Evals.Cases = len(ev.Evals)
		}
	}
	static := !aud.HasErrors() && r.EvalsProblems() == 0

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	owned := aud.Scope == contextstd.ScopeOwned
	for _, c := range discover(root, lint.Root) {
		switch {
		case c.result.Status == StatusRefused: // never downgraded to skipped
		case !static:
			c.result.Status, c.result.ExitCode, c.result.Reason = StatusSkipped, -1, reasonStatic
		case !owned && !opts.RunScripts:
			c.result.Status, c.result.ExitCode, c.result.Reason = StatusSkipped, -1, reasonUntrusted
		default:
			c.result = execute(c, timeout)
		}
		r.Scripts = append(r.Scripts, c.result)
	}
	sort.Slice(r.Scripts, func(i, j int) bool { return r.Scripts[i].Path < r.Scripts[j].Path })
	return r, nil
}
