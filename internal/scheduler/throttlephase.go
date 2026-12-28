// Phase 0.5 — usage handoffs.
//
// The conductor's usage controller decides WHICH panes the subscription
// window can no longer afford; this phase is the fleet-side half. It asks
// each chosen pane (of THIS fleet's owned board) to write a handoff, and once
// the grace has run — or the pane is already gone, or the agent exited —
// retires the run: bead handed back to open, pane closed, journal archived,
// worktree KEPT. The exception: a pending handoff for a blocked or exhausted
// run is dropped, never forced — its claim and worktree are kept for a person.
// A failed status read or hand-back, or a pane close that is
// not confirmed, leaves the handoff pending for the next tick (forceHandoff).
// It runs straight after attribute and before every other phase (see
// scheduler.go), so a run whose agent exited after writing its handoff is
// archived before reconcile marks it lost, before revive could respawn it, and
// before dead-workers could count the exit as a failed attempt.
//
// Archiving does not by itself keep reconcile off the bead. Closing a pane
// signals its wrapper, and the pane goes only when the wrapper exits, so the
// retired pane — titled with the bead — can still be in this tick's snapshot
// (taken before this phase) and in later ticks'. With the run archived, it
// looks like an orphan. The run.released this phase journals names the pane
// it retired, and reconcile's adoptable refuses any pane an archived handoff
// of that bead retired (paneRetiredByHandoff), on this tick and every later
// one.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/audit"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/throttle"
)

// The action kinds this phase reports.
const (
	HandoffRequestedKind = "handoff-requested"
	HandoffForcedKind    = "handoff-forced"
	HandoffDroppedKind   = "handoff-dropped"
	HandoffSkippedKind   = "handoff-skipped"
)

// HandoffNotice is the one ASCII line typed into a pane being retired.
func HandoffNotice(pct float64, level, beadID string, grace float64) string {
	return fmt.Sprintf("USAGE THROTTLE: the subscription window is at %.0f%% (level %s). "+
		"Write a handoff NOW: put what is done, what is in flight, the worktree/branch state "+
		"and the exact next step into bead %s's notes (`bd update %s --append-notes ...` or "+
		"`bd comments add %s`), commit and push work in progress, then exit this session. "+
		"This pane is closed in %.0fs regardless.",
		pct, level, beadID, beadID, beadID, grace)
}

// AgyFallbackHandoffNotice is the one ASCII line typed into a native
// google-ai-ultra Build pane recycled because the agy fallback became
// effective: the same handoff, for a provider fallback rather than usage.
func AgyFallbackHandoffNotice(beadID string, grace float64) string {
	return fmt.Sprintf("PROVIDER FALLBACK: google-ai-ultra quota is exhausted, so this pane is being moved "+
		"to a Claude orchestrator that delegates to agy. "+
		"Write a handoff NOW: put what is done, what is in flight, the worktree/branch state "+
		"and the exact next step into bead %s's notes (`bd update %s --append-notes ...` or "+
		"`bd comments add %s`), commit and push work in progress, then exit this session. "+
		"This pane is closed in %.0fs regardless and the bead resumes first.",
		beadID, beadID, beadID, grace)
}

// handoffAsk is the notice, the run.briefed reason and the report detail of
// a handoff request for target t at the orders' pct and level.
func handoffAsk(t HandoffTarget, pct float64, level, beadID string, grace float64) (text, reason, detail string) {
	if t.Reason == HandoffReasonAgyFallback {
		return AgyFallbackHandoffNotice(beadID, grace), HandoffReasonAgyFallback, fmt.Sprintf(
			"agy fallback: asked the native google-ai-ultra pane to write a handoff; closes in %.0fs", grace)
	}
	return HandoffNotice(pct, level, beadID, grace), "usage-throttle", fmt.Sprintf(
		"usage %.0f%% (level %s): asked the pane to write a handoff; closes in %.0fs", pct, level, grace)
}

// throttlePass is what one applyThrottle call shares with its helpers: the
// tick's world, the conductor's orders, and the report being written.
type throttlePass struct {
	board      model.Board
	snapshot   multiplexer.Snapshot
	homePaneID *string
	// tabs is this fleet's worker tabs, the set closeRunPane releases panes in.
	tabs   []multiplexer.TabInfo
	orders *ThrottleOrders
	report *TickReport
	// owns is this fleet's ownership domain (Tick's fleet.Owns).
	owns string
	// owned indexes board's active runs by run id.
	owned map[string]model.RunState
	// provider is the provider of the handoff target being handled ("" for a
	// single-provider decision); level and pct read that provider's orders.
	provider string
}

// levelFor returns the pct and level of provider's entry in the orders; "",
// no match or no Providers gives the fleet-wide Pct and Level.
func (o *ThrottleOrders) levelFor(provider string) (pct float64, level string) {
	if provider != "" {
		for _, po := range o.Providers {
			if po.Provider == provider {
				return po.Pct, po.Level
			}
		}
	}
	return o.Pct, o.Level
}

func (s *Scheduler) applyThrottle(
	board model.Board, snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo,
	homePaneID *string, ctx *FleetContext, report *TickReport,
) error {
	if ctx == nil || ctx.Throttle == nil || s.Handoffs == nil {
		return nil
	}
	p := &throttlePass{board: board, snapshot: snapshot, tabs: tabs, homePaneID: homePaneID,
		orders: ctx.Throttle, report: report, owned: map[string]model.RunState{},
		owns: s.fleet(ctx.Domain).Owns}
	for _, run := range board.Active() {
		p.owned[run.RunID] = run
	}
	pending := map[string]bool{}
	for _, h := range p.orders.Pending {
		pending[h.RunID] = true
		p.provider = h.Provider
		if err := s.settlePending(p, h); err != nil {
			return err
		}
	}
	for _, t := range p.orders.RequestHandoff {
		if pending[t.RunID] {
			continue
		}
		p.provider = t.Provider
		if err := s.requestHandoff(p, t); err != nil {
			return err
		}
	}
	return nil
}

// settlePending forces a pending handoff of an owned run once its grace has
// run, its pane is gone or its agent exited; a run not on the owned board is
// dropped only when it finished here (see runFinishedHere), and a parked one
// is dropped at once (see dropParkedPending). A blocked or exhausted run — lost
// or not, cull refused or not — is never retired by a forced handoff, which
// would hand its bead back to open and archive a run whose claim, worktree and
// journal are kept for a person.
func (s *Scheduler) settlePending(p *throttlePass, h throttle.PendingHandoff) error {
	run, ok := p.owned[h.RunID]
	if !ok {
		return s.dropFinishedPending(p, h)
	}
	if run.BlockedOrExhausted() {
		return s.dropParkedPending(p, run)
	}
	due := s.Clock().Sub(h.RequestedAt).Seconds() >= max(0, p.orders.GraceSeconds)
	if !due && !paneGone(run, p.snapshot) && !run.WorkerExited() {
		return nil
	}
	return s.forceHandoff(p, run, "asked at "+h.RequestedAt.Format(time.TimeOnly), true)
}

// dropFinishedPending drops a pending handoff whose run is not on the owned
// board. board is the OWNED board, so an absent run is either another
// domain's or finished; only a run of this fleet's domain that finished here
// is ours to drop. The domain check matters because every fleet of a
// conductor shares one store and one rotation's orders: a run another domain
// forced earlier in the rotation is archived — "finished here" — by the time
// this fleet ticks. An entry with no domain predates the field and is judged
// by the store alone.
func (s *Scheduler) dropFinishedPending(p *throttlePass, h throttle.PendingHandoff) error {
	if h.Domain != "" && !(model.RunState{Domain: h.Domain}).OwnedBy(p.owns) {
		return nil
	}
	if !s.runFinishedHere(h.RunID) {
		return nil
	}
	if err := s.Handoffs.Dropped(h.RunID, h.BeadID, "run no longer active"); err != nil {
		return err
	}
	p.report.Add(HandoffDroppedKind, h.RunID, "run no longer active; the handoff is dropped")
	s.recordFleetOp("handoff_drop", "", p.provider, "ok", "completed")
	s.auditFleet(audit.Event{
		Category: audit.CategoryThrottle,
		Action:   "handoff.drop",
		Outcome:  audit.OutcomeOK,
		RunID:    h.RunID,
		BeadID:   h.BeadID,
		Provider: p.provider,
		Reason:   "completed",
	})
	return nil
}

// handoffDroppedParked is the reason a pending handoff of a parked run is dropped with.
const handoffDroppedParked = "run parked (blocked or exhausted); kept for a person, not retired"

// dropParkedPending drops the pending handoff of a run that became blocked or exhausted after it
// was asked. Its pane is culled by park, which is the throttle's goal anyway, and forcing it
// would release and archive a run kept for a person — paneGone is true from the tick after the
// cull, so leaving it pending would force it then. Dropping, rather than holding it pending
// until the state clears, also lets hardening be marked met while a person takes their time. A
// run revived after the state clears is an ordinary slot holder the next rotation may ask again.
func (s *Scheduler) dropParkedPending(p *throttlePass, run model.RunState) error {
	if err := s.noteHandoffUnstuck(run, unstuckParked); err != nil {
		return err
	}
	if err := s.Handoffs.Dropped(run.RunID, run.BeadID, handoffDroppedParked); err != nil {
		return err
	}
	p.report.Add(HandoffDroppedKind, run.RunID, handoffDroppedParked+"; the handoff is dropped")
	s.recordFleetOp("handoff_drop", run.WorkerHarness, p.provider, "ok", "parked")
	s.auditFleet(audit.Event{
		Category: audit.CategoryThrottle,
		Action:   "handoff.drop",
		Outcome:  audit.OutcomeOK,
		RunID:    run.RunID,
		BeadID:   run.BeadID,
		Harness:  run.WorkerHarness,
		Provider: p.provider,
		Reason:   "parked",
	})
	return nil
}

// handoffSkippedParked is the detail of the action for a handoff target that is parked: it is
// neither asked nor journaled (the conductor does not choose one; this guards a board that
// changed between its rotation and this tick).
const handoffSkippedParked = "usage %.0f%% (level %s): the run is parked (blocked or exhausted), " +
	"so it was not asked for a handoff and none is pending"

// handoffSkippedKept is the detail of the action for a handoff target whose pane is outside
// this fleet's worker tabs: it is neither asked nor journaled.
const handoffSkippedKept = "usage %.0f%% (level %s): pane %s is outside this fleet's worker tabs, " +
	"so it was not asked for a handoff and none is pending"

// requestHandoff types the handoff notice into an owned run's pane and
// journals the request; a run with no pane to ask is forced at once. That
// request is journaled BEFORE the force, so a force that fails (and reports
// "still pending") really is pending, and the next tick's settlePending
// retries it. A pane kept outside this fleet's worker tabs is not typed into and
// the request is not journaled: a pending handoff's grace runs only from an ask
// the agent received. The skip is reported as a handoff-skipped action (reconcile's
// kept report is the tick's error for that pane), and the conductor passes the run
// over from the next rotation (TickReport.KeptRunIDs).
// A pane this tick's reconcile marks lost (paneLost: outside this fleet's worker
// tabs, its worker reported exiting) is not typed into either — its wrapper
// exited, so it may be a shell — and is treated as no pane to ask: journaled,
// then forced, which leaves that pane alone and finishes the next tick.
//
// A parked target (blocked or exhausted) is skipped the same way, reported as handoff-skipped.
//
// A target whose Reason is HandoffReasonAgyFallback is asked with
// AgyFallbackHandoffNotice instead and briefed with that reason; it is then
// retired by the same forced handoff, so its bead resumes first
// (ResumeFirst) onto a fallback pane.
func (s *Scheduler) requestHandoff(p *throttlePass, t HandoffTarget) error {
	run, ok := p.owned[t.RunID]
	if !ok {
		return nil
	}
	pct, level := p.orders.levelFor(t.Provider)
	if run.BlockedOrExhausted() {
		p.report.Add(HandoffSkippedKind, run.RunID,
			fmt.Sprintf(handoffSkippedParked, pct, level))
		s.recordFleetOp("handoff_skip", run.WorkerHarness, t.Provider, "skipped", "parked")
		s.auditFleet(audit.Event{
			Category: audit.CategoryThrottle,
			Action:   "handoff.skip",
			Outcome:  audit.OutcomeSkipped,
			RunID:    run.RunID,
			BeadID:   run.BeadID,
			Harness:  run.WorkerHarness,
			Provider: t.Provider,
			Reason:   "parked",
		})
		return nil
	}
	gone, verdict := paneGone(run, p.snapshot), paneInPlace
	if !gone {
		pane, _ := p.snapshot.Pane(*run.PaneID)
		verdict = s.presentPaneVerdict(run, pane, p.tabs)
	}
	if gone || verdict == paneLost {
		if err := s.journalHandoffRequest(p, run); err != nil {
			return err
		}
		how := "there was no pane to ask"
		if !gone {
			how = "its worker exited outside this fleet's worker tabs"
		}
		return s.forceHandoff(p, run, how, false)
	}
	if verdict == paneKept {
		p.report.Add(HandoffSkippedKind, run.RunID,
			fmt.Sprintf(handoffSkippedKept, pct, level, *run.PaneID))
		s.recordFleetOp("handoff_skip", run.WorkerHarness, t.Provider, "skipped", "kept")
		s.auditFleet(audit.Event{
			Category: audit.CategoryThrottle,
			Action:   "handoff.skip",
			Outcome:  audit.OutcomeSkipped,
			RunID:    run.RunID,
			BeadID:   run.BeadID,
			Harness:  run.WorkerHarness,
			Provider: t.Provider,
			Reason:   "kept",
		})
		return nil
	}
	text, reason, detail := handoffAsk(t, pct, level, run.BeadID, p.orders.GraceSeconds)
	if err := s.deliverPaneMessage(run, *run.PaneID, steerKindHandoff, text); err != nil {
		p.report.Errors = append(p.report.Errors, run.RunID+": could not request handoff: "+err.Error())
		return nil
	}
	if _, err := s.Store.Record(run.RunID, events.RunBriefed,
		map[string]any{"text": text, "reason": reason}, events.ActorScheduler); err != nil {
		return err
	}
	if err := s.journalHandoffRequest(p, run); err != nil {
		return err
	}
	p.report.Add(HandoffRequestedKind, run.RunID, detail)
	s.recordFleetOp("handoff_request", run.WorkerHarness, t.Provider, "ok", reason)
	s.auditFleet(audit.Event{
		Category: audit.CategoryThrottle,
		Action:   "handoff.request",
		Outcome:  audit.OutcomeOK,
		RunID:    run.RunID,
		BeadID:   run.BeadID,
		Harness:  run.WorkerHarness,
		Provider: t.Provider,
		Reason:   reason,
		Detail:   detail,
	})
	return nil
}

// journalHandoffRequest records in the ledger that run's handoff was
// requested now, at the orders' usage.
func (s *Scheduler) journalHandoffRequest(p *throttlePass, run model.RunState) error {
	pct, level := p.orders.levelFor(p.provider)
	return s.Handoffs.Requested(throttle.HandoffRequest{RunID: run.RunID, BeadID: run.BeadID,
		Domain: run.Domain, At: s.Clock(), Pct: pct, Level: level, Provider: p.provider})
}

// runFinishedHere reports whether this store knows the run as finished: its
// live journal says it is no longer active (completed, released), or it has
// no live journal and its directory sits in the archive (reap, dead-workers
// or a forced handoff moved it there). A run with neither belongs to another
// store/domain and is left alone.
//
// The live journal is consulted first because run ids are bead ids: a bead
// resumed after an archived run has a NEW live run under the same id, and
// that one's journal is the truth.
func (s *Scheduler) runFinishedHere(runID string) bool {
	records, err := journal.Read(s.Store.JournalPath(runID))
	if err != nil {
		return false
	}
	if len(records) == 0 {
		return s.runArchivedHere(runID)
	}
	run, err := s.Store.LoadRun(runID)
	if err != nil {
		return false
	}
	return !run.Active()
}

// runArchivedHere reports whether the archive holds a directory archiveRun
// would have named for runID. An unreadable (or absent) archive is "no".
func (s *Scheduler) runArchivedHere(runID string) bool {
	entries, err := os.ReadDir(s.Config.ArchiveDir())
	if err != nil {
		return false
	}
	return slices.ContainsFunc(entries, func(e os.DirEntry) bool {
		return e.IsDir() && archive.IsArchiveOf(e.Name(), runID)
	})
}

// (run.Lost is redundant with the PaneID check for a fold-derived run, since
// foldRunLost clears PaneID; it is kept as the explicit statement of intent.)
func paneGone(run model.RunState, snapshot multiplexer.Snapshot) bool {
	if run.Lost || run.PaneID == nil || *run.PaneID == "" {
		return true
	}
	_, ok := snapshot.Pane(*run.PaneID)
	return !ok
}

// resumeFirst is a stable partition: candidates named in beads first (in
// beads order), then the rest in their original order.
func resumeFirst(candidates []selection.Candidate, beads []string) []selection.Candidate {
	if len(beads) == 0 {
		return candidates
	}
	out := make([]selection.Candidate, 0, len(candidates))
	used := make([]bool, len(candidates))
	for _, id := range beads {
		for i, c := range candidates {
			if !used[i] && c.BeadID == id {
				used[i] = true
				out = append(out, c)
			}
		}
	}
	for i, c := range candidates {
		if !used[i] {
			out = append(out, c)
		}
	}
	return out
}

// resumeFirstWithin is resumeFirst kept inside a drain-priority tier. tiers
// maps a drain entry id to its priority this tick; nil (legacy mode) is
// resumeFirst unchanged. Otherwise candidates split into maximal consecutive
// runs of equal tiers[c.FocusEpic], resumeFirst applies to each run and the
// runs are concatenated in order, so a resumable candidate moves ahead only of
// the candidates of its own tier and never lifts a lower-priority drain over a
// higher one.
func resumeFirstWithin(candidates []selection.Candidate, beads []string, tiers map[string]int) []selection.Candidate {
	if tiers == nil {
		return resumeFirst(candidates, beads)
	}
	out := make([]selection.Candidate, 0, len(candidates))
	for start := 0; start < len(candidates); {
		end := start + 1
		for end < len(candidates) && tiers[candidates[end].FocusEpic] == tiers[candidates[start].FocusEpic] {
			end++
		}
		out = append(out, resumeFirst(candidates[start:end], beads)...)
		start = end
	}
	return out
}
