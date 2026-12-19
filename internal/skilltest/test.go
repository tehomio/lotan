// Package skilltest is the deterministic, zero-LLM test suite of an Agent
// Skills package or the owned Shachar corpus. Run audits the target
// (skillaudit: error findings fail, advisory warnings do not), validates each
// package's evals/evals.json with its fixtures and code graders
// (skillstd.ValidateEvals), and executes the bundled test scripts
// (scripts/test_* and tests/test_*) under a scrubbed environment, a timeout
// and process-group teardown. Scripts auto-run only for repo-owned skills; a
// standalone package's scripts run only when Options.RunScripts is set. It
// never calls a model or touches the network. Adapter freshness stays with
// the adapters renderer's own check.
package skilltest

import (
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/tehomio/lotan/internal/skillaudit"
	"github.com/tehomio/lotan/internal/skilllint"
	"github.com/tehomio/lotan/internal/skillstd"
)

// DefaultTimeout bounds each bundled script when Options.Timeout is unset.
const DefaultTimeout = 60 * time.Second

// Options configures a test run.
type Options struct {
	// Standards and StandardsPath select the audit standards, as in
	// skillaudit.Options.
	Standards     *skillstd.Standards
	StandardsPath string
	// RunScripts also executes the bundled scripts of standalone (untrusted)
	// packages. Owned skills always run theirs.
	RunScripts bool
	// Timeout bounds each script; zero means DefaultTimeout.
	Timeout time.Duration
	// RequireEvals turns on the completeness gate: every skill must ship a
	// matching evals/evals.json with the case modes its visibility requires
	// (see completeness.go). Off, a package without evals is not a failure.
	RequireEvals bool
}

// Skip reasons reported for a script that did not run.
const (
	reasonUntrusted = "standalone package: pass --run-scripts to execute"
	reasonStatic    = "audit or evals checks failed"
)

// Run tests target, resolved as skilllint.Lint resolves it: a standalone
// package, one owned pair or a Shachar source root. A target that cannot be
// resolved, or standards that cannot be loaded, is an error, not a failure.
func Run(target string, opts Options) (Report, error) {
	aud, err := skillaudit.Audit(target, skillaudit.Options{Standards: opts.Standards, StandardsPath: opts.StandardsPath})
	if err != nil {
		return Report{}, err
	}
	lint, err := skilllint.Lint(target)
	if err != nil {
		return Report{}, fmt.Errorf("skill test: %w", err)
	}
	root, err := os.OpenRoot(lint.Root)
	if err != nil {
		return Report{}, fmt.Errorf("skill test: %w", err)
	}
	defer func() { _ = root.Close() }()

	r := Report{Kind: lint.Kind, Audit: aud, RequireEvals: opts.RequireEvals}
	var pkgs []pkg
	seen := map[string]bool{}
	for _, s := range lint.Skills {
		if seen[s.Package] {
			continue
		}
		seen[s.Package] = true
		pkgs = append(pkgs, pkg{rel: s.Package, owned: s.Owned})
	}
	parsed := map[string]*skillstd.Evals{}
	for _, p := range pkgs {
		res, ev, ok := checkEvals(root, p.rel)
		if ok {
			parsed[p.rel] = ev
		}
		if ok || opts.RequireEvals {
			if !ok {
				res = missingEvals(p.rel)
			}
			r.Evals = append(r.Evals, res)
		}
	}
	if opts.RequireEvals {
		checkCompleteness(lint, r.Evals, parsed)
	}
	static := !aud.HasErrors()
	for _, e := range r.Evals {
		static = static && len(e.Problems) == 0
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	for _, p := range pkgs {
		for _, c := range discover(root, lint.Root, p) {
			switch {
			case c.result.Status == StatusRefused: // never downgraded to skipped
			case !static:
				c.result.Status, c.result.ExitCode, c.result.Reason = StatusSkipped, -1, reasonStatic
			case !p.owned && !opts.RunScripts:
				c.result.Status, c.result.ExitCode, c.result.Reason = StatusSkipped, -1, reasonUntrusted
			default:
				c.result = execute(c, timeout)
			}
			r.Scripts = append(r.Scripts, c.result)
		}
	}
	sort.Slice(r.Evals, func(i, j int) bool { return r.Evals[i].Path < r.Evals[j].Path })
	sort.Slice(r.Scripts, func(i, j int) bool { return r.Scripts[i].Path < r.Scripts[j].Path })
	return r, nil
}

// pkg is one skill package: its directory relative to the target root and
// whether it is repo-owned (trusted to run its scripts).
type pkg struct {
	rel   string
	owned bool
}

// checkEvals validates the package's evals/evals.json and returns its parse
// (nil when it did not decode); ok is false when the package has none.
func checkEvals(root *os.Root, rel string) (EvalsResult, *skillstd.Evals, bool) {
	dir := root
	if rel != "." {
		sub, err := root.OpenRoot(rel)
		if err != nil {
			return EvalsResult{}, nil, false // no package directory, so no evals
		}
		defer func() { _ = sub.Close() }()
		dir = sub
	}
	ev, problems, err := skillstd.ValidateEvals(dir)
	if err != nil {
		return EvalsResult{}, nil, false // skillstd.ErrNoEvals
	}
	res := EvalsResult{Path: slashJoin(rel, skillstd.EvalsRel), Problems: problems}
	if ev != nil {
		res.Cases = len(ev.Evals)
	}
	return res, ev, true
}
