// The `molecule` subcommand: declaring the beads a molecule owns, forgetting
// one, and listing what is ignored. Split from admission_cmd.go, which keeps
// the epic drain admission path and the diagnostics both subcommands share;
// nothing moved between the two.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/worker"
)

const moleculeSubcommand = "molecule"

type moleculeFlags struct {
	root, pouredBy, forget string
	beads                  stringSlice
	list                   bool
}

func runMoleculeSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	values, code, parsed := parseMoleculeFlags(argv, stdout, stderr)
	if !parsed {
		return code
	}
	cfg, err := buildWorkerClientConfig(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	st := store.New(cfg, nil)
	return executeMolecule(values, opts.json, st, stdout, stderr)
}

func parseMoleculeFlags(argv []string, stdout, stderr io.Writer) (moleculeFlags, int, bool) {
	var values moleculeFlags
	fs := newSubcommandFlags(moleculeSubcommand)
	fs.StringVar(&values.root, "root", "", "the molecule root id")
	fs.Var(&values.beads, "bead", "a bead the molecule owns (repeatable)")
	fs.StringVar(&values.pouredBy, "run", "", "the run that poured it")
	fs.StringVar(&values.forget, "forget", "", "release a molecule's beads again")
	fs.BoolVar(&values.list, "list", false, "print the current ignore list")
	// molecule reports even a missing option value at the root.
	if code, ok := parseRootReported(fs, moleculeSubcommand, argv, moleculeUsage, nil, stdout, stderr); !ok {
		return values, code, false
	}
	// `molecule` declares no positional: anything left over, including a
	// literal "--" marker, is refused.
	if code, ok := refuseRootExtras(fs, 0, stderr); !ok {
		return values, code, false
	}
	return values, exitOK, true
}

func executeMolecule(values moleculeFlags, asJSON bool, st *store.Store, stdout, stderr io.Writer) int {
	journalFile := st.JournalPath(config.SchedulerRunID)
	// Combined flags are accepted; these operations are ranked.
	if values.forget != "" {
		return forgetMolecule(journalFile, values.forget, stdout, stderr)
	}
	if values.list {
		return listMolecules(st, asJSON, stdout, stderr)
	}
	if values.root == "" {
		if _, err := fmt.Fprintln(stderr, "one of --root, --forget, or --list is required"); err != nil {
			return exitUsage
		}
		return exitError
	}
	if values.pouredBy == "" {
		values.pouredBy = worker.DefaultRunID()
	}
	if err := worker.ReportMolecule(journalFile, values.root, values.beads, values.pouredBy, nil); err != nil {
		return admissionError(stderr, err)
	}
	sched, err := st.LoadRun(config.SchedulerRunID)
	if err != nil {
		return admissionError(stderr, err)
	}
	members := map[string]struct{}{values.root: {}}
	for _, bead := range values.beads {
		members[bead] = struct{}{}
	}
	if _, err := fmt.Fprintf(stdout, "%s: declared %d bead(s); %d now ignored by every scheduler\n", values.root, len(members), len(sched.IgnoredBeads)); err != nil {
		return exitUsage
	}
	return exitOK
}

func forgetMolecule(journalFile, root string, stdout, stderr io.Writer) int {
	if err := worker.ForgetMolecule(journalFile, root, nil); err != nil {
		return admissionError(stderr, err)
	}
	if _, err := fmt.Fprintf(stdout, "forgot molecule %s; its beads are selectable again\n", root); err != nil {
		return exitUsage
	}
	return exitOK
}

func listMolecules(st *store.Store, asJSON bool, stdout, stderr io.Writer) int {
	sched, err := st.LoadRun(config.SchedulerRunID)
	if err != nil {
		return admissionError(stderr, err)
	}
	text := strings.Join(sched.IgnoredBeads, "\n")
	if text == "" {
		text = "(nothing ignored)"
	}
	emitTo(stdout, stderr, sched.IgnoredBeads, text, asJSON)
	return exitOK
}

func moleculeUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` molecule [-h] [--root ROOT] [--bead BEAD] [--run RUN]
                        [--forget ROOT] [--list]

options:
  -h, --help     show this help message and exit
  --root ROOT    the molecule root id, e.g. tevel-mol-tdbe
  --bead BEAD    repeatable: a bead the molecule owns
  --run RUN      the run that poured it (default: this pane's)
  --forget ROOT  release a molecule's beads again
  --list         print the current ignore list
`); err != nil {
		return
	}
}
