// The offline `context` command family: lint, standards, audit and test, plus
// the eval actions in context_eval_cmd.go.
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
	"github.com/tehomio/lotan/internal/contextaudit"
	"github.com/tehomio/lotan/internal/contextlint"
	"github.com/tehomio/lotan/internal/contextstd"
	"github.com/tehomio/lotan/internal/contexttest"
)

const (
	contextSubcommand = "context"

	contextLintAction      = "lint"
	contextStandardsAction = "standards"
	contextAuditAction     = "audit"
	contextTestAction      = "test"
	contextEvalAction      = "eval"
)

// contextStandardsSchema versions `context standards --json`.
const contextStandardsSchema = "lotan.context.standards/v1"

// runContextSubcommand dispatches `context <action>`. Every action reads files
// only (eval run excepted, which needs --approve-model-run), resolves its
// paths against the caller's working directory, never --repo or any configured
// root, and installs no telemetry (see run). It shares skill's flag set, exit
// codes (0 clean, 1 findings, 2 usage or operational failure) and renderers.
func runContextSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		scrubbedPrintf(stderr, "%s: context: an action is required\n", config.Program)
		contextUsage(stderr)
		return exitUsage
	}
	action, rest := argv[0], argv[1:]
	switch action {
	case "-h", "--help":
		contextUsage(stdout)
		return exitOK
	case contextLintAction:
		return runContextLint(rest, opts, stdout, stderr)
	case contextStandardsAction:
		return runContextStandards(rest, opts, stdout, stderr)
	case contextAuditAction:
		return runContextAudit(rest, opts, stdout, stderr)
	case contextTestAction:
		return runContextTest(rest, opts, stdout, stderr)
	case contextEvalAction:
		return runContextEval(rest, opts, stdout, stderr)
	}
	scrubbedPrintf(stderr, "%s: context: unknown action %q\n", config.Program, action)
	contextUsage(stderr)
	return exitUsage
}

// contextTarget parses a `context <action> <path>` command line and returns
// the one path. A false second result means the returned code is final.
func contextTarget(f *skillFlags, argv []string, stdout, stderr io.Writer) (string, int, bool) {
	if code, ok := parseSubcommand(f.fs, argv, contextUsage, stdout, stderr); !ok {
		return "", code, false
	}
	if f.fs.NArg() == 0 {
		scrubbedPrintf(stderr, "%s: the following arguments are required: path\n", config.Program)
		contextUsage(stderr)
		return "", exitUsage, false
	}
	if code, ok := refuseExtras(f.fs, 1, contextUsage, stderr); !ok {
		return "", code, false
	}
	return f.fs.Arg(0), exitOK, true
}

func runContextLint(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(contextLintAction)
	target, code, ok := contextTarget(f, argv, stdout, stderr)
	if !ok {
		return code
	}
	report, err := contextlint.Lint(target)
	if err != nil {
		return admissionError(stderr, err)
	}
	return finish(f.json(opts), report.Text(), report.JSON, report.HasErrors(), stdout, stderr)
}

func runContextAudit(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(contextAuditAction)
	standards := f.fs.String("standards", "", "standards overlay file (default: the repository overlay, if any)")
	rubric := f.fs.Bool("rubric", false, "include the active rubric criteria and their citations")
	target, code, ok := contextTarget(f, argv, stdout, stderr)
	if !ok {
		return code
	}
	report, err := contextaudit.Audit(target, contextaudit.Options{StandardsPath: *standards, Rubric: *rubric})
	if err != nil {
		return admissionError(stderr, err)
	}
	return finish(f.json(opts), report.Text(), report.JSON, report.HasErrors(), stdout, stderr)
}

func runContextTest(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(contextTestAction)
	standards := f.fs.String("standards", "", "standards overlay file (default: the repository overlay, if any)")
	runScripts := f.fs.Bool("run-scripts", false, "also run the bundled scripts of a standalone (untrusted) repository")
	timeout := f.fs.Duration("timeout", contexttest.DefaultTimeout, "per-script timeout")
	target, code, ok := contextTarget(f, argv, stdout, stderr)
	if !ok {
		return code
	}
	if *timeout <= 0 {
		scrubbedPrintf(stderr, "%s: context test: --timeout must be positive\n", config.Program)
		return exitUsage
	}
	report, err := contexttest.Run(target, contexttest.Options{StandardsPath: *standards, RunScripts: *runScripts, Timeout: *timeout})
	if err != nil {
		return admissionError(stderr, err)
	}
	return finish(f.json(opts), report.Text(), report.JSON, !report.Passed(), stdout, stderr)
}

func runContextStandards(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(contextStandardsAction)
	standards := f.fs.String("standards", "", "standards overlay file (default: the repository overlay, if any)")
	if code, ok := parseSubcommand(f.fs, argv, contextUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := refuseExtras(f.fs, 0, contextUsage, stderr); !ok {
		return code
	}
	cwd, err := os.Getwd()
	if err != nil {
		return admissionError(stderr, err)
	}
	std, err := contextstd.Resolve(cwd, *standards)
	if err != nil {
		return admissionError(stderr, err)
	}
	if f.json(opts) {
		doc, err := encodeJSONDocument(struct {
			Schema string `json:"schema"`
			*contextstd.Standards
		}{contextStandardsSchema, std})
		if err != nil {
			return admissionError(stderr, err)
		}
		scrubbedPrintf(stdout, "%s\n", doc)
		return exitOK
	}
	scrubbedPrintf(stdout, "%s", contextStandardsText(std))
	return exitOK
}

// contextStandardsText renders the merged manifest for a terminal.
func contextStandardsText(s *contextstd.Standards) string {
	var b strings.Builder
	fmt.Fprintf(&b, "standards %s (schema %d)", s.StandardsVersion, s.SchemaVersion)
	if s.Overlay != "" {
		fmt.Fprintf(&b, ", overlay %s", s.Overlay)
	}
	l := s.Limits
	fmt.Fprintf(&b, "\nlimits: entrypoint <= %d lines (target %d) and %d bytes, agent docs <= %d lines, always-loaded <= %d bytes, %d reference hops, doc jaccard <= %.2f, files <= %d bytes\n",
		l.MaxEntrypointLines, l.TargetEntrypointLinesMax, l.MaxEntrypointBytes, l.MaxAgentDocLines, l.MaxAlwaysLoadedBytes, l.MaxReferenceHops, l.MaxDocJaccard, l.MaxFileBytes)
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

func contextUsage(w io.Writer) {
	text := fmt.Sprintf(`usage: %[1]s context lint <path> [--json]
       %[1]s context standards [--standards <file>] [--json]
       %[1]s context audit <path> [--standards <file>] [--rubric] [--json]
       %[1]s context test <path> [--standards <file>] [--run-scripts] [--timeout <dur>] [--json]
       %[1]s context eval prepare [--repo <dir>] [--baseline <dir>] [--model <m>] [--thinking <level>]
                                  [--out <dir>] [--repeats N] [--json]
       %[1]s context eval run --plan <dir> --approve-model-run [--runner pi] [--pi <path>] [--model <m>] [--thinking <level>]
                              [--judge-model <m>] [--key-env <VAR>]... [--timeout <dur>] [--judge-only]
                              [--unsafe-no-sandbox] [--json]
       %[1]s context eval score --plan <dir> [--json]
       %[1]s context eval calibrate --plan <dir> --human <file> [--json]

Lint, audit and test a repository's agent context (AGENTS.md, harness
entrypoints and .agents/docs/) or one context file; print the active
standards; and run blinded context evals. --json is accepted before the
subcommand (%[1]s --json context ...) and after the action. Only eval run calls
a model, and only with --approve-model-run.
Exit 0: clean or warnings only; 1: error findings, failed tests or invalid
trials; 2: usage, invalid overlay, refusal or operational failure.
`, config.Program)
	_, _ = io.WriteString(w, text)
}
