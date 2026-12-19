// main.go is the CLI entry and the audit driver. doc.go owns this package's
// doc comment; the blank line below keeps this header out of package-doc
// position.

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"
)

// Exit codes.
const (
	exitClean    = 0
	exitFindings = 1
	exitUsage    = 2
)

// Finding severities. Only an error fails the audit.
const (
	SeverityError   = "error"
	SeverityWarning = "warning"
)

// Finding rules.
const (
	RuleParse      = "parse"
	RuleMetadata   = "scenario-metadata"
	RuleSpecRef    = "spec-ref"
	RuleSpecDrift  = "spec-drift"
	RuleBudget     = "scenario-budget"
	RuleSleep      = "no-sleep"
	RuleQuarantine = "quarantine"
	RuleFixture    = "orphan-fixture"
	RuleManifest   = "manifest"
)

// Finding is one audit result.
type Finding struct {
	Severity  string   `json:"severity"`
	Rule      string   `json:"rule"`
	File      string   `json:"file,omitempty"`
	Line      int      `json:"line,omitempty"`
	Message   string   `json:"message"`
	Scenarios []string `json:"scenarios,omitempty"`
}

// Report is the audit's whole result.
type Report struct {
	Findings       []Finding `json:"findings"`
	Tier1Scenarios int       `json:"tier1_scenarios"`
	LiveScenarios  int       `json:"live_scenarios"`
	PendingWaivers int       `json:"pending_waivers"`
	ExitCode       int       `json:"exit_code"`
}

// gitFunc runs git in the audited repository and returns its stdout.
type gitFunc func(args ...string) ([]byte, error)

// Options is one audit's inputs.
type Options struct {
	// FS is the repository tree, rooted at the repository root.
	FS fs.FS
	// Git runs git in the repository; needed only with DiffBase.
	Git gitFunc
	// DiffBase, when set, turns on the spec-drift check against
	// <DiffBase>...HEAD.
	DiffBase string
	// Now is the clock quarantine expiry is judged against.
	Now time.Time
	// Manifest is the structural coverage manifest.
	Manifest Manifest
}

// Audit runs every check. An error means the repository could not be
// audited at all (exit 2), never that it failed the audit.
func Audit(o Options) (Report, error) {
	r := Report{Findings: []Finding{}}
	scan, err := scanItest(o.FS)
	if err != nil {
		return r, fmt.Errorf("scan %s: %w", itestDir, err)
	}
	r.Findings = append(r.Findings, scan.ParseErrors...)
	for _, s := range scan.Scenarios {
		if s.Tier == 1 {
			r.Tier1Scenarios++
		} else {
			r.LiveScenarios++
		}
	}

	index, err := indexSpecs(o.FS)
	if err != nil {
		return r, err
	}
	r.Findings = append(r.Findings, checkScenarios(scan.Scenarios, index)...)
	r.Findings = append(r.Findings, checkBudget(r.Tier1Scenarios)...)
	r.Findings = append(r.Findings, checkSleeps(scan.Sleeps)...)
	r.Findings = append(r.Findings, checkQuarantines(scan.Quarantines, o.Now)...)
	fixtures, err := checkFixtures(o.FS, scan.TestSources)
	if err != nil {
		return r, err
	}
	r.Findings = append(r.Findings, fixtures...)

	manifest, pending, err := checkManifest(o.FS, o.Manifest, scan.Scenarios)
	if err != nil {
		return r, err
	}
	r.Findings = append(r.Findings, manifest...)
	r.PendingWaivers = pending

	if o.DiffBase != "" {
		drift, err := checkDrift(o.FS, o.Git, o.DiffBase, scan.Scenarios)
		if err != nil {
			return r, err
		}
		r.Findings = append(r.Findings, drift...)
	}

	sort.SliceStable(r.Findings, func(i, j int) bool {
		a, b := r.Findings[i], r.Findings[j]
		if a.Severity != b.Severity {
			return a.Severity == SeverityError
		}
		if a.File != b.File {
			return a.File < b.File
		}
		return a.Line < b.Line
	})
	r.ExitCode = exitClean
	for _, f := range r.Findings {
		if f.Severity == SeverityError {
			r.ExitCode = exitFindings
			break
		}
	}
	return r, nil
}

// repoGit runs git -C root, ignoring any GIT_DIR / GIT_WORK_TREE /
// GIT_INDEX_FILE inherited from a hook, which would point it elsewhere.
func repoGit(root string) gitFunc {
	return func(args ...string) ([]byte, error) {
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		for _, kv := range os.Environ() {
			name, _, _ := strings.Cut(kv, "=")
			if name != "GIT_DIR" && name != "GIT_WORK_TREE" && name != "GIT_INDEX_FILE" {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		out, err := cmd.Output()
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				return out, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(ee.Stderr)))
			}
			return out, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
		return out, nil
	}
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, time.Now()))
}

// run is main without the process: it parses argv, audits, prints and
// returns the exit code.
func run(argv []string, stdout, stderr io.Writer, now time.Time) int {
	flags := flag.NewFlagSet("itaudit", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("repo-root", "", "repository root to audit (required)")
	base := flags.String("diff-base", "", "git ref; check spec drift over <ref>...HEAD")
	asJSON := flags.Bool("json", false, "print the report as JSON")
	if err := flags.Parse(argv); err != nil {
		return exitUsage
	}
	if *root == "" || flags.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "usage: itaudit -repo-root <dir> [-diff-base <ref>] [-json]")
		return exitUsage
	}
	if st, err := os.Stat(*root); err != nil || !st.IsDir() {
		_, _ = fmt.Fprintf(stderr, "itaudit: -repo-root %s is not a directory\n", *root)
		return exitUsage
	}
	report, err := Audit(Options{
		FS: os.DirFS(*root), Git: repoGit(*root), DiffBase: *base, Now: now, Manifest: repoManifest,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "itaudit: %v\n", err)
		return exitUsage
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return exitUsage
		}
		return report.ExitCode
	}
	errorsN, warnings := 0, 0
	for _, f := range report.Findings {
		if f.Severity == SeverityError {
			errorsN++
		} else {
			warnings++
		}
		loc := f.File
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", f.File, f.Line)
		}
		if loc != "" {
			loc += ": "
		}
		ids := ""
		if len(f.Scenarios) > 0 {
			ids = " [" + strings.Join(f.Scenarios, ", ") + "]"
		}
		_, _ = fmt.Fprintf(stdout, "%s: %s: %s%s%s\n", f.Severity, f.Rule, loc, f.Message, ids)
	}
	_, _ = fmt.Fprintf(stdout,
		"itaudit: %d error(s), %d warning(s); tier-1 scenarios %d (target %d-%d), live %d, pending waivers %d\n",
		errorsN, warnings, report.Tier1Scenarios, budgetTargetMin, budgetTargetMax, report.LiveScenarios, report.PendingWaivers)
	return report.ExitCode
}
