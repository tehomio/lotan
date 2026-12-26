package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/drainstatus"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/term"
)

func runDrainStatus(argv []string, opts options, stdout, stderr io.Writer) int {
	asJSON := opts.json
	fs := newSubcommandFlags(drainSubcommand + " status")
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	var hubTokenFile string
	registerHubTokenFile(fs, &hubTokenFile)
	if code, ok := parseRootReported(fs, drainSubcommand+" status", argv, drainStatusUsage, drainStatusUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := refuseRootExtras(fs, 1, stderr); !ok {
		return code
	}
	hub, focus, code, ok := drainRoute(opts, hubTokenFile, stdout, stderr)
	if !ok {
		return code
	}
	if hub != nil {
		hub.asJSON = asJSON
		only := ""
		if len(fs.Args()) == 1 {
			only = fs.Args()[0]
		}
		return hub.list(only, true)
	}
	focus.asJSON = asJSON
	id := ""
	if len(fs.Args()) == 1 {
		id = fs.Args()[0]
	}
	return focus.drainStatus(id)
}

// drainEntriesFor narrows entries to the one named id. ok is false when id
// names no entry.
func drainEntriesFor(id string, entries []drains.Entry) ([]drains.Entry, bool) {
	var only []drains.Entry
	for _, entry := range entries {
		if entry.ID == id {
			only = append(only, entry)
		}
	}
	return only, len(only) > 0
}

// refuseNotDrain reports that id names no active drain and returns exitError.
// spellEmpty words an empty active list as "no drain is active" instead of an
// empty "(active: )" list.
func (c focusContext) refuseNotDrain(id string, entries []drains.Entry, spellEmpty bool) int {
	if spellEmpty && len(entries) == 0 {
		scrubbedPrintf(c.stderr, "%s is not a drain (no drain is active)\n", id)
		return exitError
	}
	active := make([]string, 0, len(entries))
	for _, entry := range entries {
		active = append(active, entry.ID)
	}
	scrubbedPrintf(c.stderr, "%s is not a drain (active: %s)\n", id, strings.Join(active, ", "))
	return exitError
}

// drainStatus measures the folded entries, or the one entry named id.
func (c focusContext) drainStatus(id string) int {
	allEntries := drains.Entries(c.board)
	mode := string(c.cfg.SelectionMode())
	client := newAdmissionBeads(c.cfg)
	if id == "" {
		report, err := drainstatus.Measure(allEntries, mode, client)
		if err != nil {
			return admissionError(c.stderr, err)
		}
		report.IdleWaitingFor = drainstatus.IdleWaitReasons(
			report.Entries,
			boardHasWorkingRun(c.board),
			boardDecisionReasons(c.board),
		)
		report.DeployAuth = drainstatus.NewDeployAuth(c.board.DeployAuth, deployAuthNow(), false, "")
		return c.emitDrainStatus(report)
	}
	only, ok := drainEntriesFor(id, allEntries)
	if !ok {
		return c.refuseNotDrain(id, allEntries, false)
	}
	report, err := drainstatus.Measure(only, mode, client)
	if err != nil {
		return admissionError(c.stderr, err)
	}
	others := make([]drains.Entry, 0, len(allEntries)-len(only))
	for _, entry := range allEntries {
		if entry.ID != id {
			others = append(others, entry)
		}
	}
	fleetEntries := report.Entries
	allMeasured := true
	if len(others) > 0 {
		otherReport, err := drainstatus.Measure(others, mode, client)
		if err != nil {
			allMeasured = false
		} else {
			fleetEntries = append(append([]drainstatus.Entry(nil), report.Entries...), otherReport.Entries...)
		}
	}
	if allMeasured {
		report.IdleWaitingFor = drainstatus.IdleWaitReasons(
			fleetEntries,
			boardHasWorkingRun(c.board),
			boardDecisionReasons(c.board),
		)
	}
	report.DeployAuth = drainstatus.NewDeployAuth(c.board.DeployAuth, deployAuthNow(), false, "")
	return c.emitDrainStatus(report)
}

// boardHasWorkingRun reports whether the board has an active, non-parked run
// that is not currently waiting on a pending question.
func boardHasWorkingRun(board model.Board) bool {
	for _, run := range board.Active() {
		if !run.Parked() && !run.NeedsInput() {
			return true
		}
	}
	return false
}

// boardDecisionReasons collects owner-decision reasons from the board: pending
// worker questions (with their question text) and human-gated parks.
func boardDecisionReasons(board model.Board) []string {
	var reasons []string
	for _, pq := range board.PendingQuestions() {
		label := pq.RunID
		if run, ok := board.Runs[pq.RunID]; ok && run.BeadID != "" {
			label = run.BeadID
		}
		text := strings.TrimSpace(pq.Question.Text)
		switch {
		case label != "" && text != "":
			reasons = append(reasons, fmt.Sprintf("%s: %s", label, text))
		case text != "":
			reasons = append(reasons, text)
		case label != "":
			reasons = append(reasons, label)
		}
	}
	seenRuns := map[string]bool{}
	appendPark := func(runID, beadID, action, kind string) {
		if runID != "" {
			if seenRuns[runID] {
				return
			}
			seenRuns[runID] = true
		}
		id := firstNonEmpty(beadID, runID)
		detail := firstNonEmpty(strings.TrimSpace(action), strings.TrimSpace(kind), "needs a person")
		if id != "" {
			reasons = append(reasons, fmt.Sprintf("%s: %s", id, detail))
		} else {
			reasons = append(reasons, detail)
		}
	}
	for _, p := range scheduler.HumanGatedParks(board) {
		appendPark(p.RunID, p.BeadID, p.Action, p.Kind)
	}
	for _, run := range board.Active() {
		if run.Parked() && run.HumanGate != nil {
			appendPark(run.RunID, run.BeadID, run.HumanGate.Action, run.HumanGate.Kind)
		}
	}
	return reasons
}

func (c focusContext) emitDrainStatus(report drainstatus.Report) int {
	if c.asJSON {
		doc, err := report.JSON()
		if err != nil {
			return admissionError(c.stderr, err)
		}
		if _, err := c.stdout.Write(term.EscapeJSONControls(doc)); err != nil {
			return exitUsage
		}
		return exitOK
	}
	if _, err := fmt.Fprint(c.stdout, term.ScrubTerminalText(report.Text())); err != nil {
		return exitUsage
	}
	return exitOK
}
