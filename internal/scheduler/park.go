// Phase 3.5 — park blocked and exhausted runs: flag the bead, cull the pane, and unflag once the run is back in a pane (respawning it is revive's job).
//
// A park that waits on a person (the human gate, humangate.go) is classified once, at flag time,
// from the blockers' labels and the focused drains' membership, both read BEFORE anything is
// written: a failed read or listing defers the whole flag to the next tick. The gate is journaled
// on run.parked. After the loop, each gated blocker bead gets ONE bd comment for all the runs
// waiting on it (comment first, then run.blocker_commented), and never a label.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/notify"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/term"
)

// ParkLabel is the bead label a parked run carries for a person; it is already a selection
// parking label (config DefaultSelection.ExcludeLabels).
const ParkLabel = "needs-human"

// parkRuns culls the panes of eligible blocked or exhausted runs and flags their beads, and
// unflags a flagged run that has resumed in a pane.
//
// The bead keeps its status, branch and worktree. Reconcile marks the culled run lost on
// the next tick. Revive skips blocked, exhausted and merged runs. Park runs after revive,
// so a run revived this tick is unflagged in the same tick. Only journal errors are returned;
// a bd failure is reported and retried next tick.
//
// Closed goals belong to reap; a merged run with an unresolved goal parks only once it reports blocked
// or exhausted, not while still finishing. The off-workflow hold overrides both exclusions. It returns this
// tick's new human-gated parks, which offWorkflowPark folds into the alert.
func (s *Scheduler) parkRuns(
	board model.Board, snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo,
	homePaneID *string, report *TickReport,
) ([]HumanGatedPark, error) {
	pt := s.newParkTick(board, report)
	pane := paneCtx{snapshot: snapshot, tabs: tabs, homePaneID: homePaneID}
	var hubParked []string
	for _, run := range board.Active() {
		if skipPark(run) {
			continue
		}
		var err error
		switch {
		case run.BlockedOrExhausted():
			err = s.parkOne(run, pt, pane, report)
			if err == nil && s.hubWorker != nil {
				hubParked = append(hubParked, run.RunID)
			}
		case run.ParkFlagged && hasLivePaneID(run):
			err = s.unflagParked(run, report)
		}
		if err != nil {
			return nil, err
		}
	}
	report.HumanGateNotice = humanGateNotice(pt.fresh)
	if err := s.commentGatedBlockers(pt, report); err != nil {
		return nil, err
	}
	for _, runID := range hubParked {
		if err := s.releaseParkedHubRun(runID, report); err != nil {
			return nil, err
		}
	}
	return pt.fresh, nil
}

// skipPark leaves closed goals to reap and leaves a merged worker alone unless
// it has reported blocked or exhausted. An interactive worker can report either
// and remain alive at its prompt; parking culls that pane and frees the slot.
// An off-workflow hold still takes precedence.
func skipPark(run model.RunState) bool {
	return (run.BeadClosed || (run.Merged() && !run.BlockedOrExhausted())) && !offWorkflowHeld(run)
}

// hasLivePaneID reports whether the run is believed to occupy a pane.
func hasLivePaneID(run model.RunState) bool {
	return !run.Lost && run.PaneID != nil && *run.PaneID != ""
}

// paneCtx is the per-tick pane state closeRunPane needs to cull a parked run's pane.
type paneCtx struct {
	snapshot   multiplexer.Snapshot
	tabs       []multiplexer.TabInfo
	homePaneID *string
}

// parkOne parks one blocked or exhausted run: flag it if it is not yet flagged, or finish adding
// the label a run.parked journaled as pending, and, when it still has a live pane ID, ask
// closeRunPane to cull its pane (closeRunPane no-ops on a pane the snapshot no longer shows). Only
// ParkLabel is ever added on the journal's say-so, because it is the only label EndParking removes.
func (s *Scheduler) parkOne(
	run model.RunState, pt *parkTick, pane paneCtx, report *TickReport,
) error {
	if !run.ParkFlagged {
		if err := s.flagParked(run, pt, report); err != nil {
			return err
		}
	} else if run.ParkLabelPending && run.ParkLabel == ParkLabel {
		if err := s.applyParkLabel(run, run.ParkLabel, report); err != nil {
			return err
		}
	}
	pt.queueFlaggedWait(run)
	if hasLivePaneID(run) {
		// No snapshot.Pane presence check: closeRunPane/ReleasePane already treat a pane the snapshot
		// no longer shows as nothing to do (no pane action, no signal), so a second guard here would
		// be redundant.
		s.closeRunPane(run, pane.snapshot, pane.tabs, pane.homePaneID, report)
	}
	if s.hubWorker != nil {
		s.hubWorker.end(run.BeadID, LeaseOutcomeParked, parkReason(run))
	}
	return nil
}

// flagParked classifies the park (the human gate), comments on the run's bead, journals run.parked — naming the label it is about to add as
// pending — and then adds that label (applyParkLabel). The journal goes before the label on purpose: the
// journal is what says the label is parking's, so a label written first and then orphaned by a failed
// journal write or a crash would look like a person's on the next tick and never be removed. Blocker labels
// are read before commenting (newParkTick), and a failed read or a failed membership listing defers the whole
// flag: nothing is commented or journaled. A Show or
// Comment failure records nothing and is retried next tick; a crash or a failed run.parked write between the comment
// and the journal can post the comment a second time on a later tick. A refused label never re-comments:
// parkOne retries the label alone while ParkLabelPending.
//
// Claiming the label before adding it has one cost. While bd keeps refusing the add, a person who adds
// ParkLabel by hand cannot be told apart from parking's own add having landed (a crash, or a failed
// run.park_labeled write, after AddLabel leaves the bead looking the same), so the retried add succeeds
// against the person's label, run.park_labeled confirms it, and EndParking removes it when the episode
// ends. That window lasts as long as bd refuses the add (it used to be one tick). Disclaiming a label
// found present on retry would leak parking's own label after such a crash, and selection skips a bead
// carrying ParkLabel, so the person's label is the one risked.
func (s *Scheduler) flagParked(run model.RunState, pt *parkTick, report *TickReport) error {
	fail := func(err error) {
		report.Errors = append(report.Errors,
			fmt.Sprintf("%s: could not flag parked run for follow-up: %v", run.RunID, err))
	}
	if err := pt.deferral(run); err != nil {
		fail(err)
		return nil
	}
	rec, err := s.Beads.Show(run.BeadID)
	if err != nil {
		fail(err)
		return nil
	}
	label := ParkLabel
	if slices.Contains(rec.Labels, ParkLabel) {
		label = ""
	}
	gate := humanGateOf(run, pt)
	if s.Config.DrainsMode() && gate != nil {
		gate.Action = drainsGateAction(gate.Action)
	}
	if err := s.Beads.Comment(run.BeadID, parkComment(run, label, gate)); err != nil {
		fail(err)
		return nil
	}
	ev, err := s.Store.Record(run.RunID, events.RunParked, parkedData(run, label, gate), events.ActorScheduler)
	if err != nil {
		return err
	}
	detail := parkReason(run) + " — flagged for follow-up; bead kept in_progress with its worktree"
	if parkLeavesBeadAsIs(run) {
		detail = parkReason(run) + " — flagged for follow-up; bead, pull request, branch and worktree left as they are"
	}
	if statusDerivedBlock(run) && !parkLeavesBeadAsIs(run) {
		detail = parkReason(run) + " — flagged for follow-up; bead keeps its current bd status (blocked), with its worktree"
	}
	if gate != nil {
		detail += " — needs a person: " + gate.Action
	}
	report.Add("parked", run.RunID, detail)
	s.notify(notify.KindParked, run, parkReason(run), "")
	pt.queueFreshWait(run, gate, ev.TS)
	if label == "" {
		return nil
	}
	return s.applyParkLabel(run, label, report)
}

// deferral is why the run's flag must wait for a later tick, or nil: one of its named blockers
// could not be read, or the focused drains' membership could not be listed.
func (pt *parkTick) deferral(run model.RunState) error {
	named := namedBlockers(run, pt.board)
	for _, id := range named {
		if e := pt.unreadable[id]; e != nil {
			return fmt.Errorf("cannot read blocker %s: %w", term.ScrubName(id), e)
		}
	}
	if len(named) > 0 && pt.drainErr != nil {
		return pt.drainErr
	}
	return nil
}

// humanGateOf classifies the run's park; nil when it needs no person.
func humanGateOf(run model.RunState, pt *parkTick) *model.HumanGate {
	gated, action, blockers, kind := HumanGate(run, pt.board, pt.sel)
	if !gated {
		return nil
	}
	return &model.HumanGate{Kind: kind, Action: action, Blockers: blockers}
}

// drainsGateAction rewrites a human-gate action, which humangate.go words for
// focus drains, into the drain surface's commands: allowing a bead is
// `<program> drain allow <bead>...`, and widening or ending the work is
// editing the drain list. The rewrites are literal and applied in order.
func drainsGateAction(action string) string {
	focusAllow := config.Program + " focus --allow "
	var out strings.Builder
	for {
		i := strings.Index(action, focusAllow)
		if i < 0 {
			break
		}
		out.WriteString(action[:i] + config.Program + " drain allow ")
		action = action[i+len(focusAllow):]
		// The ids this one command allows end at its closing parenthesis.
		end := strings.Index(action, ")")
		if end < 0 {
			end = len(action)
		}
		out.WriteString(strings.ReplaceAll(action[:end], " --allow ", " "))
		action = action[end:]
	}
	out.WriteString(action)
	return strings.ReplaceAll(out.String(),
		"widen the focus ("+config.Program+" focus <epic-id>) or end it ("+config.Program+" focus --clear)",
		"widen the drain list ("+config.Program+" drain add <epic-id>) or end a drain ("+config.Program+" drain remove <id>)")
}

// parkedData is the run.parked event payload.
func parkedData(run model.RunState, label string, gate *model.HumanGate) map[string]any {
	data := map[string]any{
		"label":         label,
		"label_pending": label != "",
		"reason":        parkReason(run),
		"node":          parkNode(run),
		"blocked_by":    append([]string{}, run.BlockedBy...),
	}
	if gate != nil {
		data["human_gate"] = map[string]any{"kind": gate.Kind, "action": gate.Action, "blockers": append([]string{}, gate.Blockers...)}
	}
	return data
}

// applyParkLabel adds the label run.parked journaled as pending and journals run.park_labeled. bd label
// add of a label the bead already carries exits 0, so the retry after a crash between the two writes is
// safe. A refused add is reported and retried next tick (parkOne); only a journal failure is returned.
func (s *Scheduler) applyParkLabel(run model.RunState, label string, report *TickReport) error {
	if err := s.Beads.AddLabel(run.BeadID, label); err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"%s: could not add the %s label to the parked run's bead: %v; retried next tick", run.RunID, label, err))
		return nil
	}
	_, err := s.Store.Record(run.RunID, events.RunParkLabeled, map[string]any{"label": label}, events.ActorScheduler)
	return err
}

// LabelRemover is the one bd call EndParking makes; beads.Client satisfies it.
type LabelRemover interface {
	RemoveLabel(beadID, label string) error
}

// EndParking ends a run's parking episode: it resumed in a pane (unflagParked), its bead is
// handed back to open, or its journal is about to be archived. Removing exactly the label parking
// added is a rule of ending the episode, not of resume alone: a bead handed back still carrying
// ParkLabel, which selection excludes, is silently never picked again.
//
// A run that is not ParkFlagged is left alone. A flagged run has its label removed only when
// run.parked recorded adding it AND it equals ParkLabel — the journal is data, so no other label
// is ever removed on its say-so; a label that was already on the bead when the run was parked (run.parked then names no label) stays.
// A person's label added later, during a refused-add window, is removed (see flagParked). run.unparked is then
// journaled; on the scheduler's archiveRun that must happen BEFORE the journal moves (archiveRun refuses to
// archive without it), while `shachar release` warns and archives anyway because the label is already off.
// labelErr is RemoveLabel's own error: nothing is journaled, and the caller reports it rather than let it
// block a release, so a person can remove the label by hand. err is a journal write failure.
// removed reports whether a label bd confirmed adding (run.park_labeled, or a run.parked written before
// label_pending) was removed; a label still pending was only claimed, so its removal runs (bd may have
// added it before a crash) but removed is false.
//
// bd label remove of a label the bead no longer carries exits 0, so both retries are harmless: the
// removal re-run on the tick after RemoveLabel succeeded but run.unparked failed to journal, and the
// removal of a label run.parked journaled as pending that bd never added.
//
// TRUST: the journal is trusted data. A forged or hand-edited run.parked that records
// label needs-human on a bead whose label a person set makes this remove the person's
// label. bd keeps no record of who added a label, and a check here would read the same
// journal, so this is accepted: forging it needs journal write access, which can already
// forge run.completed or run.released (tevel-m9zu6.225).
func EndParking(st *store.Store, labels LabelRemover, run model.RunState) (removed bool, labelErr, err error) {
	if !run.ParkFlagged {
		return false, nil, nil
	}
	label := ""
	if run.ParkLabel == ParkLabel {
		label = ParkLabel
		if err := labels.RemoveLabel(run.BeadID, label); err != nil {
			return false, err, nil
		}
	}
	_, err = st.Record(run.RunID, events.RunUnparked, map[string]any{"label": label}, events.ActorScheduler)
	return label != "" && !run.ParkLabelPending, nil, err
}

// endParking is EndParking for a run the scheduler itself archives (archiveRun): a refused
// removal is a report error, never a reason to keep the run on the board.
func (s *Scheduler) endParking(run model.RunState, report *TickReport) error {
	removed, labelErr, err := EndParking(s.Store, s.Beads, run)
	if labelErr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"%s: could not remove the %s label before archiving it: %v; remove it by hand so the fleet can select the bead again",
			run.RunID, ParkLabel, labelErr))
	}
	if err == nil && removed {
		report.Add("unparked", run.RunID, "archived; removed the "+ParkLabel+" label")
	}
	return err
}

// unflagParked removes the label parking added from a run that has resumed in a pane, and
// journals run.unparked; a refused removal is reported and retried next tick.
func (s *Scheduler) unflagParked(run model.RunState, report *TickReport) error {
	removed, labelErr, err := EndParking(s.Store, s.Beads, run)
	if labelErr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"%s: could not remove the %s label after it resumed: %v", run.RunID, ParkLabel, labelErr))
		return nil
	}
	if err != nil {
		return err
	}
	detail := "resumed in pane " + *run.PaneID
	if removed {
		detail += "; removed the " + ParkLabel + " label"
	}
	report.Add("unparked", run.RunID, detail)
	return nil
}

// humanGateNotice is ONE line batching this tick's new human-gated parks; "" when there are none. ScrubName
// deletes tab and newline (adjacent words fuse); strings.Fields then collapses any run of Unicode whitespace,
// U+2028 included, to one space.
func humanGateNotice(fresh []HumanGatedPark) string {
	if len(fresh) == 0 {
		return ""
	}
	parts := make([]string, 0, len(fresh))
	for _, p := range fresh {
		parts = append(parts, p.RunID+" on "+p.BeadID+": "+p.Action)
	}
	line := fmt.Sprintf("%s: %d parked run(s) need a person: %s", config.Program, len(fresh), strings.Join(parts, "; "))
	return strings.Join(strings.Fields(term.ScrubName(line)), " ")
}
