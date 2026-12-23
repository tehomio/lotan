// The offline `persona` command family: lint, standards, audit and test, plus
// the eval actions in persona_eval_cmd.go.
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
	"github.com/tehomio/lotan/internal/personaaudit"
	"github.com/tehomio/lotan/internal/personalint"
	"github.com/tehomio/lotan/internal/personastd"
	"github.com/tehomio/lotan/internal/personatest"
)

const (
	personaSubcommand = "persona"

	personaLintAction      = "lint"
	personaStandardsAction = "standards"
	personaAuditAction     = "audit"
	personaTestAction      = "test"
	personaEvalAction      = "eval"
)

// personaStandardsSchema versions `persona standards --json`.
const personaStandardsSchema = "lotan.persona.standards/v1"

// runPersonaSubcommand dispatches `persona <action>`. Every action reads files
// only (eval run excepted, which needs --approve-model-run), resolves its
// paths against the caller's working directory, never --repo or any configured
// root, and installs no telemetry (see run). It shares skill's flag set, exit
// codes (0 clean, 1 findings, 2 usage or operational failure) and renderers.
func runPersonaSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		scrubbedPrintf(stderr, "%s: persona: an action is required\n", config.Program)
		personaUsage(stderr)
		return exitUsage
	}
	action, rest := argv[0], argv[1:]
	switch action {
	case "-h", "--help":
		personaUsage(stdout)
		return exitOK
	case personaLintAction:
		return runPersonaLint(rest, opts, stdout, stderr)
	case personaStandardsAction:
		return runPersonaStandards(rest, opts, stdout, stderr)
	case personaAuditAction:
		return runPersonaAudit(rest, opts, stdout, stderr)
	case personaTestAction:
		return runPersonaTest(rest, opts, stdout, stderr)
	case personaEvalAction:
		return runPersonaEval(rest, opts, stdout, stderr)
	}
	scrubbedPrintf(stderr, "%s: persona: unknown action %q\n", config.Program, action)
	personaUsage(stderr)
	return exitUsage
}

// personaTarget parses a `persona <action> <path>` command line and returns
// the one path. A false second result means the returned code is final.
func personaTarget(f *skillFlags, argv []string, stdout, stderr io.Writer) (string, int, bool) {
	if code, ok := parseSubcommand(f.fs, argv, personaUsage, stdout, stderr); !ok {
		return "", code, false
	}
	if f.fs.NArg() == 0 {
		scrubbedPrintf(stderr, "%s: the following arguments are required: path\n", config.Program)
		personaUsage(stderr)
		return "", exitUsage, false
	}
	if code, ok := refuseExtras(f.fs, 1, personaUsage, stderr); !ok {
		return "", code, false
	}
	return f.fs.Arg(0), exitOK, true
}

func runPersonaLint(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(personaLintAction)
	target, code, ok := personaTarget(f, argv, stdout, stderr)
	if !ok {
		return code
	}
	report, err := personalint.Lint(target)
	if err != nil {
		return admissionError(stderr, err)
	}
	return finish(f.json(opts), report.Text(), report.JSON, report.HasErrors(), stdout, stderr)
}

func runPersonaAudit(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(personaAuditAction)
	standards := f.fs.String("standards", "", "standards overlay file (default: the repository overlay, if any)")
	rubric := f.fs.Bool("rubric", false, "include the active rubric criteria and their citations")
	target, code, ok := personaTarget(f, argv, stdout, stderr)
	if !ok {
		return code
	}
	report, err := personaaudit.Audit(target, personaaudit.Options{StandardsPath: *standards, Rubric: *rubric})
	if err != nil {
		return admissionError(stderr, err)
	}
	return finish(f.json(opts), report.Text(), report.JSON, report.HasErrors(), stdout, stderr)
}

func runPersonaTest(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(personaTestAction)
	standards := f.fs.String("standards", "", "standards overlay file (default: the repository overlay, if any)")
	runScripts := f.fs.Bool("run-scripts", false, "also run the bundled scripts of a standalone (untrusted) persona")
	timeout := f.fs.Duration("timeout", personatest.DefaultTimeout, "per-script timeout")
	target, code, ok := personaTarget(f, argv, stdout, stderr)
	if !ok {
		return code
	}
	if *timeout <= 0 {
		scrubbedPrintf(stderr, "%s: persona test: --timeout must be positive\n", config.Program)
		return exitUsage
	}
	report, err := personatest.Run(target, personatest.Options{StandardsPath: *standards, RunScripts: *runScripts, Timeout: *timeout})
	if err != nil {
		return admissionError(stderr, err)
	}
	return finish(f.json(opts), report.Text(), report.JSON, !report.Passed(), stdout, stderr)
}

func runPersonaStandards(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(personaStandardsAction)
	standards := f.fs.String("standards", "", "standards overlay file (default: the repository overlay, if any)")
	if code, ok := parseSubcommand(f.fs, argv, personaUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := refuseExtras(f.fs, 0, personaUsage, stderr); !ok {
		return code
	}
	cwd, err := os.Getwd()
	if err != nil {
		return admissionError(stderr, err)
	}
	std, err := personastd.Resolve(cwd, *standards)
	if err != nil {
		return admissionError(stderr, err)
	}
	if f.json(opts) {
		doc, err := encodeJSONDocument(struct {
			Schema string `json:"schema"`
			*personastd.Standards
		}{personaStandardsSchema, std})
		if err != nil {
			return admissionError(stderr, err)
		}
		scrubbedPrintf(stdout, "%s\n", doc)
		return exitOK
	}
	scrubbedPrintf(stdout, "%s", personaStandardsText(std))
	return exitOK
}

// personaStandardsText renders the merged manifest for a terminal.
func personaStandardsText(s *personastd.Standards) string {
	var b strings.Builder
	fmt.Fprintf(&b, "standards %s (schema %d)", s.StandardsVersion, s.SchemaVersion)
	if s.Overlay != "" {
		fmt.Fprintf(&b, ", overlay %s", s.Overlay)
	}
	l := s.Limits
	fmt.Fprintf(&b, "\nlimits: description <= %d chars (target %d), body <= %d lines (target %d), persona files <= %d (0 = unlimited), sibling jaccard <= %.2f, files <= %d bytes\n",
		l.MaxDescriptionChars, l.TargetDescriptionCharsMax, l.MaxBodyLines, l.TargetBodyLinesMax, l.MaxPersonaFiles, l.MaxSiblingJaccard, l.MaxFileBytes)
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

func personaUsage(w io.Writer) {
	text := fmt.Sprintf(`usage: %[1]s persona lint <path> [--json]
       %[1]s persona standards [--standards <file>] [--json]
       %[1]s persona audit <path> [--standards <file>] [--rubric] [--json]
       %[1]s persona test <path> [--standards <file>] [--run-scripts] [--timeout <dur>] [--json]
       %[1]s persona eval prepare --persona <path|name> [--baseline <path|name>] [--model <m>] [--thinking <level>]
                                  [--baseline-model <m>] [--baseline-thinking <level>] [--cases <file>]
                                  [--roster <repo-root>] [--out <dir>] [--repeats N] [--json]
       %[1]s persona eval run --plan <dir> --approve-model-run [--runner pi] [--pi <path>] [--model <m>] [--thinking <level>]
                              [--judge-model <m>] [--key-env <VAR>]... [--timeout <dur>] [--judge-only]
                              [--unsafe-no-sandbox] [--json]
       %[1]s persona eval score --plan <dir> [--json]
       %[1]s persona eval calibrate --plan <dir> --human <file> [--json]

Lint, audit and test a standalone persona (a <name>.md file or a directory
holding PERSONA.md), one owned core or overlay persona, or every persona of a
Shachar repository root; print the active standards; and run blinded persona
evals. --json is accepted before the subcommand (%[1]s --json persona ...) and
after the action. Only eval run calls a model, and only with --approve-model-run.
Exit 0: clean or warnings only; 1: error findings, failed tests or invalid
trials; 2: usage, refusal or operational failure.
`, config.Program)
	_, _ = io.WriteString(w, text)
}
