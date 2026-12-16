// The `import` command family: pull tickets from an external issue tracker
// into beads, deduplicated by external_ref (internal/trackerbridge).
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment.

package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/trackerbridge"
)

const (
	importSubcommand = "import"

	importGitHubSource   = "github"
	importExternalSource = "external"

	importDrainAdded  = "added"
	importDrainFailed = "failed"
)

// importRunner runs gh, bd and the operator's fetch_command; nil means
// process.Default. A seam for tests.
var importRunner process.Runner

// importDocument is the `import --json` document (trackerbridge.Schema).
type importDocument struct {
	Schema   string         `json:"schema"`
	Source   string         `json:"source"`
	Created  int            `json:"created"`
	Existing int            `json:"existing"`
	Results  []importResult `json:"results"`
}

// importResult is one imported ticket; Drain is set only under --drain.
type importResult struct {
	trackerbridge.Outcome
	Drain string `json:"drain,omitempty"`
}

// runImportSubcommand dispatches `import github` and `import external`.
// Exit 0: every ticket was created or already present (and drained, under
// --drain); 1: the import or a drain admission failed; 2: usage.
func runImportSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		scrubbedPrintf(stderr, "%s: import: a source is required\n", config.Program)
		importUsage(stderr)
		return exitUsage
	}
	source, rest := argv[0], argv[1:]
	switch source {
	case "-h", "--help":
		importUsage(stdout)
		return exitOK
	case importGitHubSource:
		return runImportGitHub(rest, opts, stdout, stderr)
	case importExternalSource:
		return runImportExternal(rest, opts, stdout, stderr)
	}
	scrubbedPrintf(stderr, "%s: import: unknown source %q\n", config.Program, source)
	importUsage(stderr)
	return exitUsage
}

func runImportGitHub(argv []string, opts options, stdout, stderr io.Writer) int {
	var (
		issue        int
		label, query string
		repo         string
		limit        int
		drain        bool
	)
	fs := newSubcommandFlags(importSubcommand + " " + importGitHubSource)
	fs.IntVar(&issue, "issue", 0, "import this one issue number")
	fs.StringVar(&label, "label", "", "import the open issues carrying this label")
	fs.StringVar(&query, "query", "", "import the open issues matching this GitHub issue search query")
	fs.StringVar(&repo, "repo", "", "read [HOST/]OWNER/REPO instead of the repository's own remote")
	fs.IntVar(&limit, "limit", trackerbridge.DefaultGitHubLimit, "import at most this many issues from a list")
	fs.BoolVar(&drain, "drain", false, "admit each imported bead as a one-bead drain")
	if code, ok := parseSubcommand(fs, argv, importUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := refuseExtras(fs, 0, importUsage, stderr); !ok {
		return code
	}
	if fs.Changed("issue") && (issue <= 0 || label != "" || query != "") {
		scrubbedPrintf(stderr, "%s: import github: --issue takes a positive number and excludes --label and --query\n", config.Program)
		return exitUsage
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	importer := trackerbridge.GitHubImporter{Runner: importRunner, Dir: cfg.RepoRoot, Repo: repo, Host: cfg.Forge.Host}
	var tickets []trackerbridge.Ticket
	if fs.Changed("issue") {
		var ticket trackerbridge.Ticket
		if ticket, err = importer.Issue(issue); err == nil {
			tickets = []trackerbridge.Ticket{ticket}
		}
	} else {
		tickets, err = importer.List(label, query, limit)
	}
	if err != nil {
		return admissionError(stderr, err)
	}
	return finishImport(cfg, opts, importGitHubSource, tickets, drain, stdout, stderr)
}

func runImportExternal(argv []string, opts options, stdout, stderr io.Writer) int {
	var drain bool
	fs := newSubcommandFlags(importSubcommand + " " + importExternalSource)
	fs.BoolVar(&drain, "drain", false, "admit the imported bead as a one-bead drain")
	if code, ok := parseSubcommand(fs, argv, importUsage, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() != 1 {
		scrubbedPrintf(stderr, "%s: import external: exactly one REF is required\n", config.Program)
		importUsage(stderr)
		return exitUsage
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	external := cfg.Tracker.External
	if external.Adapter != "command" {
		scrubbedPrintf(stderr, "%s: import external needs [tracker.external] adapter = \"command\" and a fetch_command in a local config layer\n", config.Program)
		return exitError
	}
	ticket, err := trackerbridge.CommandImporter{Runner: importRunner, Dir: cfg.RepoRoot, Fetch: external.FetchCommand}.Ticket(fs.Arg(0))
	if err != nil {
		return admissionError(stderr, err)
	}
	return finishImport(cfg, opts, importExternalSource, []trackerbridge.Ticket{ticket}, drain, stdout, stderr)
}

// finishImport writes tickets into the tracker, optionally admits each bead as
// a drain, and reports the result.
func finishImport(
	cfg config.Config, opts options, source string, tickets []trackerbridge.Ticket, drain bool, stdout, stderr io.Writer,
) int {
	outcomes, importErr := trackerbridge.Import(trackerbridge.BDStore{Runner: importRunner, Dir: trackerDirFor(cfg)}, tickets)
	doc := importDocument{Schema: trackerbridge.Schema, Source: source, Results: make([]importResult, 0, len(outcomes))}
	for _, outcome := range outcomes {
		if outcome.Action == trackerbridge.ActionCreated {
			doc.Created++
		} else {
			doc.Existing++
		}
		doc.Results = append(doc.Results, importResult{Outcome: outcome})
	}
	code := exitOK
	if drain && len(doc.Results) > 0 {
		code = drainImported(opts, doc.Results, stderr)
	}
	if importErr != nil {
		code = admissionError(stderr, importErr)
	}
	emitTo(stdout, stderr, doc, renderImport(doc), opts.json)
	return code
}

// drainImported admits each imported bead as a one-bead drain, recording the
// outcome on the result. A refusal is reported on stderr and makes the exit
// non-zero; it does not stop the remaining beads.
func drainImported(opts options, results []importResult, stderr io.Writer) int {
	// drainAdd's own "added" line would corrupt the --json document, so the
	// import reports the outcome itself.
	focus, code, ok := drainContext(opts, io.Discard, stderr)
	if !ok {
		return code
	}
	code = exitOK
	for i := range results {
		note := "imported from " + results[i].ExternalRef
		if focus.drainAdd(results[i].Bead, note, nil, false) == exitOK {
			results[i].Drain = importDrainAdded
		} else {
			results[i].Drain = importDrainFailed
			code = exitError
		}
	}
	return code
}

func renderImport(doc importDocument) string {
	var b strings.Builder
	for _, r := range doc.Results {
		fmt.Fprintf(&b, "%s %s <- %s  %s", r.Action, r.Bead, r.ExternalRef, r.Title)
		if r.Drain != "" {
			fmt.Fprintf(&b, "  [drain %s]", r.Drain)
		}
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "%d created, %d already imported", doc.Created, doc.Existing)
	return term.ScrubTerminalText(b.String())
}

func importUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` import [-h] {github,external} ...

commands:
  github [--issue N | --label L | --query Q] [--repo [HOST/]OWNER/REPO]
         [--limit N] [--drain]
                import GitHub issues with gh as beads whose external_ref is
                gh-<number>; an issue already imported is left alone
  external REF [--drain]
                import one ticket with [tracker.external] fetch_command
                ({ref} expands to REF) as a bead whose external_ref is REF
  --drain       admit each imported bead as a one-bead drain

--json prints a `+trackerbridge.Schema+` document.
`); err != nil {
		return
	}
}
