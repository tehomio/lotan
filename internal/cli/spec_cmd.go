// The offline `spec` command family: `spec check` runs the bidirectional
// spec-to-test traceability check of internal/spectrace under the resolved
// lifecycle [spec_tests] policy.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment.

package cli

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/spectrace"
)

const (
	specSubcommand = "spec"

	specCheckAction = "check"

	// specDefaultDiffBase is the diff base when [worktree] base_ref is empty.
	specDefaultDiffBase = "origin/main"
)

// runSpecSubcommand dispatches `spec <action>`. check reads files and git
// history only and installs no telemetry (see run). Exit 0: clean, or skipped
// because [spec_tests] is disabled; 1: coverage, dangling-reference or drift
// findings; 2: usage, configuration or git failure.
func runSpecSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		scrubbedPrintf(stderr, "%s: spec: an action is required\n", config.Program)
		specUsage(stderr)
		return exitUsage
	}
	action, rest := argv[0], argv[1:]
	switch action {
	case "-h", "--help":
		specUsage(stdout)
		return exitOK
	case specCheckAction:
		return runSpecCheck(rest, opts, stdout, stderr)
	}
	scrubbedPrintf(stderr, "%s: spec: unknown action %q\n", config.Program, action)
	specUsage(stderr)
	return exitUsage
}

func runSpecCheck(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(specCheckAction)
	diffBase := f.fs.String("diff-base", "", "git ref the diff-scoped checks compare HEAD against (default: [worktree] base_ref in diff mode)")
	all := f.fs.Bool("all", false, "require every requirement to be covered, whatever coverage_mode says")
	requireEvery := f.fs.Bool("require-every-spec", false, "require every spec file to have a linked test or be fully waived")
	if code, ok := parseNoPositional(f.fs, argv, specUsage, stdout, stderr); !ok {
		return code
	}
	if f.fs.Changed("diff-base") && (strings.TrimSpace(*diffBase) == "" || strings.HasPrefix(*diffBase, "-")) {
		scrubbedPrintf(stderr, "%s: spec check: --diff-base must name a git ref, not %q\n", config.Program, *diffBase)
		return exitUsage
	}
	cfg, err := resolveConfig(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	lifecycleOpts, err := config.LifecycleOptions(cfg.RepoRoot)
	if err != nil {
		return admissionError(stderr, err)
	}
	policy, err := lifecycleconfig.ResolveSpecTestsLayered(lifecycleOpts)
	if err != nil {
		return admissionError(stderr, err)
	}

	report := spectrace.SkippedReport()
	if policy.Enabled.Value || *all || *requireEvery {
		o := spectrace.Options{
			FS:               os.DirFS(cfg.RepoRoot),
			Git:              spectrace.RepoGit(cfg.RepoRoot),
			SpecGlob:         policy.SpecGlob.Value,
			TestGlobs:        policy.TestGlobs.Value,
			DiffBase:         *diffBase,
			CoverageMode:     policy.CoverageMode.Value,
			RequireEverySpec: policy.RequireEverySpec.Value || *requireEvery,
		}
		if policy.WaiverFile.Value != nil {
			o.WaiverFile = *policy.WaiverFile.Value
		}
		if *all {
			o.CoverageMode = spectrace.CoverageAll
		}
		if o.DiffBase == "" && o.CoverageMode == spectrace.CoverageDiff {
			o.DiffBase = cfg.Worktree.BaseRef
			if o.DiffBase == "" {
				o.DiffBase = specDefaultDiffBase
			}
		}
		var checkErr error
		report, checkErr = spectrace.Check(o)
		if checkErr != nil {
			scrubbedPrintf(stderr, "%s: spec check: %v\n", config.Program, checkErr)
		}
	}

	if f.json(opts) {
		out, err := encodeJSONDocument(report)
		if err != nil {
			return admissionError(stderr, err)
		}
		scrubbedPrintf(stdout, "%s\n", out)
	} else if report.ExitCode != spectrace.ExitError {
		scrubbedPrintf(stdout, "%s", specCheckText(report))
	}
	return report.ExitCode
}

func specCheckText(r spectrace.Report) string {
	if r.Skipped {
		return "spec check: skipped ([spec_tests] is disabled; pass --all or --require-every-spec to run it)\n"
	}
	var b strings.Builder
	for _, f := range r.Findings {
		loc := f.File
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", f.File, f.Line)
		}
		fmt.Fprintf(&b, "%s [%s] %s: %s\n", f.Severity, f.Rule, loc, f.Message)
	}
	base := r.DiffBase
	if base == "" {
		base = "none"
	}
	fmt.Fprintf(&b, "spec check (coverage %s, diff base %s): %d/%d requirements covered (%d waived), %d/%d spec files covered (%d waived), %d findings\n",
		r.CoverageMode, base, r.RequirementsCovered, r.RequirementsTotal, r.RequirementsWaived,
		r.SpecsCovered, r.SpecsTotal, r.SpecsWaived, len(r.Findings))
	return b.String()
}

func specUsage(w io.Writer) {
	text := fmt.Sprintf(`usage: %[1]s spec check [--diff-base REF] [--all] [--require-every-spec] [--json]

Check bidirectional traceability between OpenSpec requirements and the tests
that protect them, under the repository's resolved lifecycle [spec_tests]
policy. --diff-base scopes drift and diff coverage to REF...HEAD (default in
diff mode: [worktree] base_ref, else %[2]s); --all requires every requirement
to be covered; --require-every-spec requires every spec file to have a linked
test or be fully waived. With [spec_tests] disabled and neither strict flag,
the check is skipped. --json is accepted before the subcommand and after the
action and emits lotan.spec.check/v1. Reads files and git history only.
Exit 0: clean or skipped; 1: findings; 2: usage, configuration or git error.
`, config.Program, specDefaultDiffBase)
	_, _ = io.WriteString(w, text)
}
