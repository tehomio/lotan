package main

import (
	"fmt"
	"io"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/naming"
	"github.com/tehomio/lotan/internal/store"
)

// adoptFlags holds the parsed adopt flags.
type adoptFlags struct{ pane, run string }

// runAdoptSubcommand implements the supervisor-side adoption command. Its
// caller owns registration in main.go; keeping this handler direct makes its
// effects testable without a real zellij session or beads process.
func runAdoptSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	values, code, ok := parseAdoptFlags(argv, stdout, stderr)
	if !ok {
		return code
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return lifecycleError(stderr, err.Error())
	}
	return executeAdopt(values, opts, cfg, stdout, stderr)
}

func parseAdoptFlags(argv []string, stdout, stderr io.Writer) (adoptFlags, int, bool) {
	var values adoptFlags
	fs := newSubcommandFlags(adoptSubcommand)
	fs.StringVar(&values.pane, "pane", "", "zellij pane id")
	fs.StringVar(&values.run, "run", "", "bead id")
	// pflag parses interspersed and answers -h/--help itself (ErrHelp).
	if code, ok := parseSubcommand(fs, argv, adoptUsage, stdout, stderr); !ok {
		return values, code, false
	}
	// The required flag is checked BEFORE the residue refusal, because a missing
	// required flag is reported ahead of any extras: `adopt --` reports the
	// missing --pane, not the marker. The check is on PRESENCE: `--pane ""`
	// passes.
	if !fs.Changed("pane") {
		return values, lifecycleError(stderr, "the following arguments are required: --pane"), false
	}
	if code, ok := lifecycleRefuseResidue(fs, adoptSubcommand, stderr); !ok {
		return values, code, false
	}
	return values, exitOK, true
}

func executeAdopt(values adoptFlags, opts options, cfg config.Config, stdout, stderr io.Writer) int {
	session, err := sessionName(opts.session, cfg)
	if err != nil {
		return lifecycleError(stderr, err.Error())
	}
	client, err := newLifecycleMux(cfg, opts.multiplexer, session)
	if err != nil {
		return lifecycleError(stderr, err.Error())
	}
	snapshot, err := client.Snapshot()
	if err != nil {
		return lifecycleError(stderr, err.Error())
	}
	pane, found := snapshot.Pane(values.pane)
	if !found {
		return lifecycleError(stderr, fmt.Sprintf("no such pane: %s", values.pane))
	}
	runID, err := adoptRunID(values.run, pane, cfg.Selection.BeadIDPattern)
	if err != nil {
		return lifecycleError(stderr, err.Error())
	}
	req := adoption{
		st: store.New(cfg, lifecycleClock), cfg: cfg, runID: runID, pane: pane,
	}
	if err := req.record(); err != nil {
		return lifecycleError(stderr, err.Error())
	}
	if _, err := fmt.Fprintf(stdout, "adopted %s -> %s\n", runID, pane.PaneID); err != nil {
		return exitUsage
	}
	return exitOK
}

func adoptRunID(explicit string, pane multiplexer.PaneInfo, pattern string) (string, error) {
	runID := explicit
	var err error
	if runID == "" {
		runID, err = naming.BeadIDFromTitle(pane.Title, pattern)
	}
	if err != nil {
		return "", err
	}
	if runID == "" {
		return "", fmt.Errorf("pane %s title has no bead id; pass --run explicitly", pane.PaneID)
	}
	if err := validateRunID(runID, externalRun); err != nil {
		return "", err
	}
	return runID, nil
}

// adoption is one `adopt` invocation, resolved: the run and the pane it is
// adopted into.
type adoption struct {
	st    *store.Store
	cfg   config.Config
	runID string
	pane  multiplexer.PaneInfo
}

// record journals the adoption. The repository has one fleet, which owns every
// run: the journalled domain is that fleet's resolved identity (fleetDomain),
// and no attribution event is needed because the run is the fleet's already.
func (a adoption) record() error {
	if _, err := a.st.LoadRun(a.runID); err != nil {
		return err
	}
	_, err := a.st.Record(a.runID, events.RunAdopted, map[string]any{"pane_id": a.pane.PaneID, "tab_id": multiplexer.TabIDJournalValue(a.pane.TabID), "source": "manual", "domain": fleetDomain(a.cfg)}, events.ActorScheduler)
	return err
}

func adoptUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] adopt --pane PANE [--run RUN]\n", config.Program); err != nil {
		return
	}
}
