// Package personatest is the deterministic, zero-LLM test suite of a persona
// or the owned Shachar persona corpus. Run audits the target (personaaudit:
// error findings fail, advisory warnings do not), validates each persona's
// evals/evals.json with its fixtures and code graders
// (personastd.ValidateCompanionEvals), and executes the bundled test scripts
// (evals/scripts/test_* and evals/tests/test_*) under a scrubbed environment,
// a timeout and process-group teardown. Scripts auto-run only for repo-owned
// (core or overlay) personas; a standalone persona's scripts run only when
// Options.RunScripts is set. It never calls a model or touches the network.
// Adapter freshness stays with the adapters renderer's own check.
package personatest

import (
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/tehomio/lotan/internal/personaaudit"
	"github.com/tehomio/lotan/internal/personalint"
	"github.com/tehomio/lotan/internal/personastd"
)

// DefaultTimeout bounds each bundled script when Options.Timeout is unset.
const DefaultTimeout = 60 * time.Second

// Options configures a test run.
type Options struct {
	// Standards and StandardsPath select the audit standards, as in
	// personaaudit.Options.
	Standards     *personastd.Standards
	StandardsPath string
	// RunScripts also executes the bundled scripts of standalone (untrusted)
	// personas. Owned personas always run theirs.
	RunScripts bool
	// Timeout bounds each script; zero means DefaultTimeout.
	Timeout time.Duration
}

// Skip reasons reported for a script that did not run.
const (
	reasonUntrusted = "standalone persona: pass --run-scripts to execute"
	reasonStatic    = "audit or evals checks failed"
)

// Run tests target, resolved as personalint.Lint resolves it: a standalone
// persona, one owned persona or a Shachar repository root. A target that
// cannot be resolved, or standards that cannot be loaded, is an error, not a
// failure.
func Run(target string, opts Options) (Report, error) {
	aud, err := personaaudit.Audit(target, personaaudit.Options{Standards: opts.Standards, StandardsPath: opts.StandardsPath})
	if err != nil {
		return Report{}, err
	}
	lint, err := personalint.Lint(target)
	if err != nil {
		return Report{}, fmt.Errorf("persona test: %w", err)
	}
	root, err := os.OpenRoot(lint.Root)
	if err != nil {
		return Report{}, fmt.Errorf("persona test: %w", err)
	}
	defer func() { _ = root.Close() }()

	r := Report{Kind: lint.Kind, Audit: aud}
	var pkgs []pkg
	seen := map[string]bool{}
	for _, p := range lint.Personas {
		if !p.Target || p.Companion == "" || seen[p.Companion] {
			continue
		}
		seen[p.Companion] = true
		pkgs = append(pkgs, pkg{companion: p.Companion, owned: p.Owned})
	}
	for _, p := range pkgs {
		if res, ok := checkEvals(root, p.companion); ok {
			r.Evals = append(r.Evals, res)
		}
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

// pkg is one persona's companion directory, relative to the target root ("."
// for a standalone persona directory), and whether the persona is repo-owned
// (trusted to run its scripts).
type pkg struct {
	companion string
	owned     bool
}

// evalsDir is the persona's evals directory, relative to the target root.
func (p pkg) evalsDir() string { return slashJoin(p.companion, personastd.EvalsDir) }

// checkEvals validates the companion's evals/evals.json; ok is false when the
// persona has none.
func checkEvals(root *os.Root, companion string) (EvalsResult, bool) {
	dir := root
	if companion != "." {
		sub, err := root.OpenRoot(companion)
		if err != nil {
			return EvalsResult{}, false // no companion directory, so no evals
		}
		defer func() { _ = sub.Close() }()
		dir = sub
	}
	ev, problems, err := personastd.ValidateCompanionEvals(dir)
	if err != nil {
		return EvalsResult{}, false // personastd.ErrNoEvals
	}
	res := EvalsResult{Path: slashJoin(companion, personastd.EvalsDir+"/"+personastd.EvalsFile), Problems: problems}
	if ev != nil {
		res.Cases = len(ev.Evals)
	}
	return res, true
}
