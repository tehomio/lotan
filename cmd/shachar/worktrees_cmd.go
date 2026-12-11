// The `worktrees` subcommand: a thin CLI over internal/worktreesweep.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/worktreesweep"
)

const worktreesSubcommand = "worktrees"

// worktreeSweeper is the part of worktreesweep.Sweeper this command uses; it
// is declared here so a test stands in for the package.
type worktreeSweeper interface {
	Plan() (worktreesweep.Report, error)
	Apply() (worktreesweep.Report, error)
}

// newWorktreeSweeper builds the sweeper the command runs; a seam for tests.
var newWorktreeSweeper = func(deps worktreesweep.Deps) worktreeSweeper {
	return worktreesweep.New(deps)
}

// worktreesEntryJSON is one entry of the --json document.
type worktreesEntryJSON struct {
	Kind      string `json:"kind"`
	Path      string `json:"path"`
	BeadID    string `json:"bead_id"`
	RunID     string `json:"run_id"`
	Branch    string `json:"branch"`
	Head      string `json:"head"`
	Verdict   string `json:"verdict"`
	Reason    string `json:"reason"`
	Detail    string `json:"detail"`
	Outcome   string `json:"outcome"`
	SavedRef  string `json:"saved_ref"`
	SavedHash string `json:"saved_hash"`
	Err       string `json:"err"`
}

// worktreesPayload is the --json document of `worktrees`.
type worktreesPayload struct {
	Applied bool                 `json:"applied"`
	Entries []worktreesEntryJSON `json:"entries"`
}

func newWorktreesPayload(applied bool, report worktreesweep.Report) worktreesPayload {
	entries := make([]worktreesEntryJSON, 0, len(report.Entries))
	for _, e := range report.Entries {
		entries = append(entries, worktreesEntryJSON{
			Kind: e.Kind, Path: e.Path, BeadID: e.BeadID, RunID: e.RunID, Branch: e.Branch, Head: e.Head,
			Verdict: string(e.Verdict), Reason: e.Reason, Detail: e.Detail, Outcome: string(e.Outcome),
			SavedRef: e.SavedRef, SavedHash: e.SavedHash, Err: e.Err,
		})
	}
	return worktreesPayload{Applied: applied, Entries: entries}
}

// worktreesReported is the lead word of a report verdict in the human
// rendering.
const worktreesReported = "reported"

// worktreesError writes one diagnostic line to stderr and returns exitError,
// or exitUsage when stderr itself cannot be written.
func worktreesError(stderr io.Writer, format string, args ...any) int {
	if _, err := fmt.Fprintf(stderr, format, args...); err != nil {
		return exitUsage
	}
	return exitError
}

// runWorktreesSubcommand prints every worktree, directory, scratch path and
// hidden ref with the sweep's verdict on it; with --apply it acts on every
// reap verdict first. It runs whether or not [worktree] sweep_enabled is set
// and needs no multiplexer session.
func runWorktreesSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) > 0 {
		switch argv[0] {
		case "setup":
			return runWorktreesSetup(argv[1:], opts, stdout, stderr)
		case "sync":
			return runWorktreesSync(argv[1:], stdout, stderr)
		case "cleanup":
			return runWorktreesCleanup(argv[1:], opts, stdout, stderr)
		}
	}
	var apply bool
	fs := newSubcommandFlags(worktreesSubcommand)
	fs.BoolVar(&apply, "apply", false, "run the sweep now and act on every reap verdict")
	if code, ok := parseNoPositional(fs, argv, worktreesUsage, stdout, stderr); !ok {
		return code
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return worktreesError(stderr, "%s: %v\n", config.Program, err)
	}
	sweeper := newWorktreeSweeper(worktreesweep.Deps{
		Config: &cfg, Store: store.New(cfg, lifecycleClock), Beads: beads.NewCLIWithDir(nil, trackerDirFor(cfg)),
	})
	var report worktreesweep.Report
	if apply {
		report, err = sweeper.Apply()
	} else {
		report, err = sweeper.Plan()
	}
	if err != nil {
		return worktreesError(stderr, "%s: %s: %v\n", config.Program, worktreesSubcommand, err)
	}
	out, err := renderWorktreesOutput(opts, apply, report)
	if err != nil {
		return worktreesError(stderr, "could not render JSON output: %v\n", err)
	}
	if _, err := io.WriteString(stdout, out); err != nil {
		return exitUsage
	}
	if worktreesFailed(report) {
		return exitError
	}
	return exitOK
}

// renderWorktreesOutput is the whole stdout document, newline-terminated:
// the --json payload or the human rendering. Only the JSON encoding can fail.
func renderWorktreesOutput(opts options, apply bool, report worktreesweep.Report) (string, error) {
	if !opts.json {
		return renderWorktrees(apply, report) + "\n", nil
	}
	encoded, err := encodeJSONDocument(newWorktreesPayload(apply, report))
	if err != nil {
		return "", err
	}
	return string(encoded) + "\n", nil
}

// worktreesFailed reports whether any entry's removal failed.
func worktreesFailed(report worktreesweep.Report) bool {
	for _, e := range report.Entries {
		if e.Outcome == worktreesweep.OutcomeFailed {
			return true
		}
	}
	return false
}

// renderWorktrees is the human rendering: one line per entry in the report's
// order, then one summary line. A Plan line leads with the verdict (a report
// verdict reads "reported"); an Apply line leads with the outcome. Columns
// are separated by two spaces. Paths, details and errors are untrusted text,
// so the whole document is scrubbed once.
func renderWorktrees(applied bool, report worktreesweep.Report) string {
	lines := make([]string, 0, len(report.Entries)+1)
	counts := map[string]int{}
	for _, e := range report.Entries {
		lead, line := worktreeLine(applied, e)
		counts[lead]++
		lines = append(lines, line)
	}
	lines = append(lines, worktreesSummary(applied, len(report.Entries), counts))
	return term.ScrubTerminalText(strings.Join(lines, "\n"))
}

// worktreeLine renders one entry and returns its lead word (counted in the
// summary) with the whole line.
func worktreeLine(applied bool, e worktreesweep.Entry) (lead, line string) {
	lead = string(e.Verdict)
	if e.Verdict == worktreesweep.VerdictReport {
		lead = worktreesReported
	}
	if applied {
		lead = string(e.Outcome)
	}
	cols := []string{lead, e.Kind, e.Path}
	if e.BeadID != "" {
		cols = append(cols, e.BeadID)
	}
	cols = append(cols, e.Reason)
	if e.Detail != "" {
		cols = append(cols, e.Detail)
	}
	if e.SavedRef != "" {
		cols = append(cols, "saved "+e.SavedRef+" "+e.SavedHash)
	}
	if e.Outcome == worktreesweep.OutcomeFailed {
		cols = append(cols, "error: "+e.Err)
	}
	return lead, strings.Join(cols, "  ")
}

// worktreesSummary is the closing line: the entry count, then the per-lead
// counts in the fixed order of the mode.
func worktreesSummary(applied bool, n int, counts map[string]int) string {
	order := []string{string(worktreesweep.VerdictReap), string(worktreesweep.VerdictKeep), worktreesReported}
	if applied {
		order = []string{string(worktreesweep.OutcomeRemoved), string(worktreesweep.OutcomeKept), string(worktreesweep.OutcomeFailed)}
	}
	noun := "entries"
	if n == 1 {
		noun = "entry"
	}
	summary := fmt.Sprintf("%d %s", n, noun)
	var parts []string
	for _, word := range order {
		if counts[word] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[word], word))
		}
	}
	if len(parts) > 0 {
		summary += ": " + strings.Join(parts, ", ")
	}
	return summary
}

func worktreesUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s worktrees [--apply | setup|sync|cleanup ...]\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "List every worktree with its sweep verdict (--apply reaps now), or manage linked worktrees with setup, sync, or cleanup."); err != nil {
		return
	}
}
