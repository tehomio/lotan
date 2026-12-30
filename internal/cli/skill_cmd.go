// The offline `skill` command family: lint, standards, audit and test, plus
// the eval actions in skill_eval_cmd.go.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment.

package cli

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/skillaudit"
	"github.com/tehomio/lotan/internal/skilllint"
	"github.com/tehomio/lotan/internal/skillstd"
	"github.com/tehomio/lotan/internal/skilltest"
	"github.com/tehomio/lotan/internal/term"
)

const (
	skillSubcommand = "skill"
	skillLintAction = "lint"

	skillStandardsAction = "standards"
	skillAuditAction     = "audit"
	skillTestAction      = "test"
	skillEvalAction      = "eval"
)

// exitLintFindings is the skill commands' status when the target has error
// findings or failed tests: distinct from exitUsage, which covers usage and
// operational failures.
const exitLintFindings = 1

// skillStandardsSchema versions `skill standards --json`.
const skillStandardsSchema = "lotan.skill.standards/v1"

// skillFlags is the flag set every skill action shares: its own --json, which
// is honoured as well as the global one.
type skillFlags struct {
	fs    *pflag.FlagSet
	local bool
}

func newSkillFlags(name string) *skillFlags {
	f := &skillFlags{fs: newSubcommandFlags(name)}
	f.fs.BoolVar(&f.local, "json", false, "machine-readable output")
	return f
}

// json reports whether either the global or the subcommand --json is set.
func (f *skillFlags) json(opts options) bool { return opts.json || f.local }

// runSkillSubcommand dispatches `skill <action>`. Every action reads files
// only (eval run excepted, which needs --approve-model-run), resolves its
// paths against the caller's working directory, never --repo or any configured
// root, and installs no telemetry (see run).
func runSkillSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		scrubbedPrintf(stderr, "%s: skill: an action is required\n", config.Program)
		skillUsage(stderr)
		return exitUsage
	}
	action, rest := argv[0], argv[1:]
	switch action {
	case "-h", "--help":
		skillUsage(stdout)
		return exitOK
	case skillLintAction:
		return runSkillLint(rest, opts, stdout, stderr)
	case skillStandardsAction:
		return runSkillStandards(rest, opts, stdout, stderr)
	case skillAuditAction:
		return runSkillAudit(rest, opts, stdout, stderr)
	case skillTestAction:
		return runSkillTest(rest, opts, stdout, stderr)
	case skillEvalAction:
		return runSkillEval(rest, opts, stdout, stderr)
	}
	scrubbedPrintf(stderr, "%s: skill: unknown action %q\n", config.Program, action)
	skillUsage(stderr)
	return exitUsage
}

// skillTarget parses a `skill <action> <path>` command line and returns the
// one path. A false second result means the returned code is final.
func skillTarget(f *skillFlags, argv []string, stdout, stderr io.Writer) (string, int, bool) {
	if code, ok := parseSubcommand(f.fs, argv, skillUsage, stdout, stderr); !ok {
		return "", code, false
	}
	if f.fs.NArg() == 0 {
		scrubbedPrintf(stderr, "%s: the following arguments are required: path\n", config.Program)
		skillUsage(stderr)
		return "", exitUsage, false
	}
	if code, ok := refuseExtras(f.fs, 1, skillUsage, stderr); !ok {
		return "", code, false
	}
	return f.fs.Arg(0), exitOK, true
}

// writeSkillJSON writes an engine-rendered JSON document with the CLI's
// control-character escaping.
func writeSkillJSON(w io.Writer, doc []byte) {
	_, _ = w.Write(term.EscapeJSONControls(doc))
}

// finish prints a report as text or as the JSON document render returns and
// maps failed to exit 1.
func finish(asJSON bool, text string, render func() ([]byte, error), failed bool, stdout, stderr io.Writer) int {
	if asJSON {
		doc, err := render()
		if err != nil {
			return admissionError(stderr, err)
		}
		writeSkillJSON(stdout, doc)
	} else {
		scrubbedPrintf(stdout, "%s", text)
	}
	if failed {
		return exitLintFindings
	}
	return exitOK
}

func runSkillLint(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(skillLintAction)
	target, code, ok := skillTarget(f, argv, stdout, stderr)
	if !ok {
		return code
	}
	report, err := skilllint.Lint(target)
	if err != nil {
		return admissionError(stderr, err)
	}
	return finish(f.json(opts), report.Text(), report.JSON, report.HasErrors(), stdout, stderr)
}

func runSkillAudit(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(skillAuditAction)
	standards := f.fs.String("standards", "", "standards overlay file (default: the repository overlay, if any)")
	rubric := f.fs.Bool("rubric", false, "include the active rubric criteria and their citations")
	target, code, ok := skillTarget(f, argv, stdout, stderr)
	if !ok {
		return code
	}
	report, err := skillaudit.Audit(target, skillaudit.Options{StandardsPath: *standards, Rubric: *rubric})
	if err != nil {
		return admissionError(stderr, err)
	}
	return finish(f.json(opts), report.Text(), report.JSON, report.HasErrors(), stdout, stderr)
}

func runSkillTest(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(skillTestAction)
	standards := f.fs.String("standards", "", "standards overlay file (default: the repository overlay, if any)")
	runScripts := f.fs.Bool("run-scripts", false, "also run the bundled scripts of a standalone (untrusted) package")
	timeout := f.fs.Duration("timeout", skilltest.DefaultTimeout, "per-script timeout")
	requireEvals := f.fs.Bool("require-evals", false, "require every skill to ship complete evals (modes, assertions, router delegation)")
	target, code, ok := skillTarget(f, argv, stdout, stderr)
	if !ok {
		return code
	}
	if *timeout <= 0 {
		scrubbedPrintf(stderr, "%s: skill test: --timeout must be positive\n", config.Program)
		return exitUsage
	}
	report, err := skilltest.Run(target, skilltest.Options{StandardsPath: *standards, RunScripts: *runScripts, Timeout: *timeout, RequireEvals: *requireEvals})
	if err != nil {
		return admissionError(stderr, err)
	}
	return finish(f.json(opts), report.Text(), report.JSON, !report.Passed(), stdout, stderr)
}

func runSkillStandards(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(skillStandardsAction)
	standards := f.fs.String("standards", "", "standards overlay file (default: the repository overlay, if any)")
	if code, ok := parseSubcommand(f.fs, argv, skillUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := refuseExtras(f.fs, 0, skillUsage, stderr); !ok {
		return code
	}
	cwd, err := os.Getwd()
	if err != nil {
		return admissionError(stderr, err)
	}
	std, err := skillstd.Resolve(cwd, *standards)
	if err != nil {
		return admissionError(stderr, err)
	}
	if f.json(opts) {
		doc, err := encodeJSONDocument(struct {
			Schema string `json:"schema"`
			*skillstd.Standards
		}{skillStandardsSchema, std})
		if err != nil {
			return admissionError(stderr, err)
		}
		scrubbedPrintf(stdout, "%s\n", doc)
		return exitOK
	}
	scrubbedPrintf(stdout, "%s", standardsText(std))
	return exitOK
}

// standardsText renders the merged manifest for a terminal.
func standardsText(s *skillstd.Standards) string {
	var b strings.Builder
	fmt.Fprintf(&b, "standards %s (schema %d)", s.StandardsVersion, s.SchemaVersion)
	if s.Overlay != "" {
		fmt.Fprintf(&b, ", overlay %s", s.Overlay)
	}
	l := s.Limits
	fmt.Fprintf(&b, "\nlimits: description <= %d chars (target %d), body <= %d lines (target %d), %d reference hops, sibling jaccard <= %.2f, files <= %d bytes\n",
		l.MaxDescriptionChars, l.TargetDescriptionCharsMax, l.MaxBodyLines, l.TargetBodyLinesMax, l.MaxReferenceHops, l.MaxSiblingJaccard, l.MaxFileBytes)
	fmt.Fprintf(&b, "structure: required %s; order %s\n", strings.Join(s.Structure.RequiredSections, " "), strings.Join(s.Structure.CanonicalOrder, " "))
	b.WriteString("rules:\n")
	for _, r := range s.Rules {
		state := r.Severity
		if r.Suppressed {
			state = "suppressed"
		}
		fmt.Fprintf(&b, "  %-26s %-8s %-10s %s\n", r.ID, r.Mode, state, r.Summary)
	}
	b.WriteString("sources:\n")
	for _, src := range s.Sources {
		fmt.Fprintf(&b, "  %-18s %s, %s (%d) %s\n", src.ID, src.Org, src.Title, src.Year, src.Ref)
	}
	return b.String()
}

func skillUsage(w io.Writer) {
	text := fmt.Sprintf(`usage: %[1]s skill lint <path> [--json]
       %[1]s skill standards [--standards <file>] [--json]
       %[1]s skill audit <path> [--standards <file>] [--rubric] [--json]
       %[1]s skill test <path> [--standards <file>] [--run-scripts] [--timeout <dur>] [--require-evals] [--json]
       %[1]s skill eval prepare --skill <path> [--baseline <path>] [--cases <file>] [--catalog <dir>] [--out <dir>] [--repeats N] [--json]
       %[1]s skill eval prepare (--all | --filter <glob>... | --affected <git-ref>) [--root <dir>] [--catalog <dir>]
                                [--out <dir>] [--repeats N] [--no-reuse | --reuse-from <dir>...] [--json]
       %[1]s skill eval run --plan <dir> --approve-model-run [--runner pi] [--pi <path>] [--model <m>] [--judge-model <m>]
                            [--key-env <VAR>]... [--timeout <dur>] [--judge-only] [--parallel N] [--max-cost-usd F]
                            [--bead <id>] [--unsafe-no-sandbox] [--json]
       %[1]s skill eval waive --plan <dir> (--trial <id> | --case <id> [--skill <name>]) --reason <text> [--by <name>] [--json]
       %[1]s skill eval score --plan <dir> [--json]
       %[1]s skill eval calibrate --plan <dir> --human <file> [--json]
       %[1]s skill eval budget --epic <id> [--set <usd>] [--json]

Lint, audit and test a standalone skill package (a directory holding SKILL.md,
or SKILL.md), one owned skill or workflow pair, or every owned pair of a
Shachar source root; print the active standards; and run blinded skill evals.
--json is accepted before the subcommand (%[1]s --json skill ...) and after the action.
Only eval run calls a model, and only with --approve-model-run.
test --require-evals also fails a skill whose evals/evals.json is missing,
names another skill, lacks the case modes its visibility needs (advertised:
trigger, anti-trigger, loaded; hidden: loaded, no trigger) or has a loaded
case without assertions, and, for a corpus, a hidden skill its parent router
does not cover.
eval prepare in corpus mode selects owned skills under --root (default .):
--all, --filter globs over skill names (repeatable; narrows --all or
--affected), or --affected <ref>, the blast radius since a git ref (edited
skills, the parent router of an edited hidden skill, and every advertised
skill when advertised metadata or an adapter template changed). It writes a
suite (suite.json, one ablation plan per skill under skills/<name>/, advertised
skills carrying their advertised siblings as catalog) that eval run and eval
score detect. --affected drops every skill whose content is identical to
origin/main, whatever the ref; when nothing is left the suite is empty, and
run and score pass it with no model call. Corpus prepare stages, per skill,
the newest earlier passing result (0 invalid, 0 missing; from the evidence
store plus --reuse-from suites, default every .lotan/eval-runs/*/ suite)
whose skill package,
sandbox inputs, cases, trial count and catalog descriptions are identical;
eval run reuses it only when the model (explicit --model or the harness's
resolved default model), judge model, harness and runner versions, sandbox
mode, timeout and credential source also match, and runs every other skill in
full. --no-reuse forces a full run. The evidence store,
<git-common-dir>/lotan/eval-evidence (outside git ~/.lotan/eval-evidence),
is shared by every worktree and survives worktree removal: eval run publishes
each run skill's verified evidence to it, and prepare backfills it from its
reuse sources.
eval run --parallel runs up to 8 trials at once; --max-cost-usd
estimates cost before starting (from evidence-store history, repriced token
history, or a staged-bytes price floor; reused skills count $0) and refuses
(exit 2, nothing written, no model called) when the cap cannot cover it,
or proceeds with a warning when the model is unknown/unpriced and stops
starting trials and judgments once spend reaches the cap (or at the first
call it cannot price), exiting 1 with unstarted trials missing.
When --bead (default $LOTAN_RUN) resolves to an epic, eval run records hold
and settle spend on that epic; when the epic has an eval budget (set with
%[1]s skill eval budget --epic <id> --set <usd>), eval run tightens the
effective cap to the remaining epic budget and, if the estimate would exceed
it (or remaining <= 0), asks an admin-only question in the run journal for a
person to answer via %[1]s answer (refusing exit 2 without a journal or on
any answer other than "approve"; there is no self-approval flag).
Trials ended by a provider safety filter are recorded as provider-refused
(distinct from invalid), never retried or judged, and fail eval score until a
human operator outside a worker pane ($LOTAN_RUN unset) records a
tamper-checked waiver under waivers/<trial>.json via eval waive. Verified
waived refusals are excluded from pass-rate denominators and accepted by eval
score and corpus reuse (with waivers_sha256 verification and visible waiver
metadata); unwaived refusals are never reused.
eval score of a suite passes only when every skill has no invalid, missing or
unwaived provider-refused trial, a with_skill pass rate of 1 (or verified
waived refusals with no failing case) and no reject verdict; a reused skill is
re-verified against tamper and reported as reused with its source suite and
commit.
Exit 0: clean or warnings only; 1: error findings, failed tests, or invalid or
unwaived provider-refused trials; 2: usage, refusal or operational failure.
`, config.Program)
	_, _ = io.WriteString(w, text)
}
