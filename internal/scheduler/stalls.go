// Phase 7: noticing a pane whose agent has stopped, without asking it.
//
// The cooperative signals all need the agent to be running: it reports a
// block, an exhaustion, or a question. An agent frozen at a prompt is
// running none of that, which is exactly why this check reads the pane
// from outside instead. Two independent signals must agree, and neither
// alone means anything: the pane has journalled nothing for the grace (a
// long shell command is silent too), and its screen is byte-identical
// across the settle gap (any screen is still between repaints).
//
// KNOWN LIMIT — this is an inference, and it cannot see the difference
// between a stopped agent and a pane sitting on a long shell command that
// prints nothing: quiescent journal plus a static screen is exactly what
// both look like. Nothing here detects "busy"; what keeps a working pane
// unflagged is grace_seconds being long enough that a real agent will have
// journalled something inside it, and the empirical fact that a real agent
// harness repaints its footer within settle_seconds — an observation about
// the harness, not a property this code enforces.
//
// A pane whose agent has reported NOTHING since its spawn or revive (only the
// wrapper's own worker.started and friends) is judged on the shorter
// stall.first_report_grace_seconds instead, so an agent stuck at a harness
// prompt such as project trust is marked in minutes. The screen confirmation is
// unchanged, and the grace only ever shortens the check.
//
// It never focuses a pane and never types into one. The whole of its
// interaction with a stalled agent is reading what is already on its
// screen.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/worker"
)

// stallCandidate is one run past its quiet grace, carrying the quiet
// duration it was measured with.
// quiet is measured BEFORE confirmStalls' settle sleep, since that is the
// number the grace was judged against; a fresh reading afterwards would
// report the settle gap as part of the silence and overstate it.
type stallCandidate struct {
	run   model.RunState
	quiet float64
	// firstReport is true when the first-report grace, not GraceSeconds,
	// selected this run.
	firstReport bool
}

// stallGrace is the quiet threshold run is judged against, and whether the
// first-report grace set it. The first-report grace applies only to a pane whose
// agent has said nothing since its spawn or revive (AwaitingFirstReport), whose
// wrapper has not exited (dead workers are the dead-worker phase's business), and
// only when it is shorter than GraceSeconds — it never lengthens the check.
func (s *Scheduler) stallGrace(run model.RunState) (float64, bool) {
	grace := s.Config.Stall.GraceSeconds
	first := s.Config.Stall.FirstReportGraceSeconds
	if first > 0 && first < grace && run.AwaitingFirstReport && !run.WorkerExited() {
		return first, true
	}
	return grace, false
}

// stallReason is the run.stalled reason when the ordinary grace selected the
// run; the spelling is pinned by a test.
const stallReason = "nothing journalled for %ds and the screen did not change over %ss"

// reason is the sentence journalled for c's stall: firstReportStallReason when
// the first-report grace selected it, stallReason otherwise.
func (c stallCandidate) reason(quiet int64, settle float64) string {
	format := stallReason
	if c.firstReport {
		format = firstReportStallReason
	}
	return fmt.Sprintf(format, quiet, generalFloat(settle))
}

// firstReportStallReason is the run.stalled reason when the first-report grace
// selected the run; the spelling is pinned by a test.
const firstReportStallReason = "its agent has reported nothing since the pane started " +
	"(quiet %ds) and the screen did not change over %ss — it may be waiting at a " +
	"harness prompt, such as project trust"

const (
	heartbeatStallReason            = "nothing journalled for %ds and the worker heartbeat did not advance over %ss"
	firstReportHeartbeatStallReason = "its agent has reported nothing since the pane started " +
		"(quiet %ds) and the worker heartbeat did not advance over %ss"
)

func (c stallCandidate) heartbeatReason(quiet int64, settle float64) string {
	format := heartbeatStallReason
	if c.firstReport {
		format = firstReportHeartbeatStallReason
	}
	return fmt.Sprintf(format, quiet, generalFloat(settle))
}

// checkStalledPanes is the phase entry point: gather every run whose
// silence has crossed the grace, then confirm each with two screen samples.
//
// Turning the check off RETRACTS every past assertion — see
// retractEveryStall.
//
// A run whose pane sits outside this fleet's own worker tabs (tabs, judged
// against snapshot) is never a candidate, and a stall it already carries is
// retracted: reconcilePanes keeps such a run while its worker may still be
// running, and asserting a stall there would retitle a pane in a tab this
// fleet does not hold and stamp [STALLED] on this fleet's tab names, neither
// of which holds the pane. The kept-pane report already tells the
// operator to go and look. A run reconcile kept this tick is skipped the same
// way, also when the fleet has no worker tab (a worker-named pane elsewhere).
// With no tabs otherwise, or a pane missing from snapshot (spawned or revived
// after it was taken), the run is judged as before.
func (s *Scheduler) checkStalledPanes(
	board model.Board, snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo, report *TickReport,
) error {
	stall := s.Config.Stall
	if !stall.Enabled || stall.GraceSeconds <= 0 {
		return s.retractEveryStall(board, report)
	}
	active := board.Active()
	sortRuns(active)
	var candidates []stallCandidate
	for _, run := range active {
		if s.keptOutsideWorkerTabs(run.RunID) || outsideWorkerTabs(run, snapshot, tabs) {
			if err := s.clearStall(run, stallOutsideWorkerTabs, report); err != nil {
				return err
			}
			continue
		}
		if superseded := StallSupersededBy(run); superseded != "" {
			if err := s.clearStall(run, superseded, report); err != nil {
				return err
			}
			continue
		}
		quiet := s.quietFor(run)
		if quiet == nil {
			if err := s.clearStall(run, "its clock is unreadable", report); err != nil {
				return err
			}
			continue
		}
		grace, firstReport := s.stallGrace(run)
		if *quiet < grace {
			if err := s.clearStall(run, "its agent journalled an event", report); err != nil {
				return err
			}
			continue
		}
		candidates = append(candidates, stallCandidate{run: run, quiet: *quiet, firstReport: firstReport})
	}
	if len(candidates) == 0 {
		return nil
	}
	return s.confirmStalls(candidates, stall.SettleSeconds, report)
}

// stallOutsideWorkerTabs is the reason journalled when a stall is retracted
// because the run's pane is no longer in this fleet's worker tabs.
const stallOutsideWorkerTabs = "its pane is outside this fleet's worker tabs"

// outsideWorkerTabs reports whether run's pane is in snapshot but in none of
// tabs. False when tabs is empty or the pane is not in snapshot; a run
// reconcile kept this tick is covered separately by keptOutsideWorkerTabs.
func outsideWorkerTabs(run model.RunState, snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo) bool {
	if run.PaneID == nil || len(tabs) == 0 {
		return false
	}
	pane, found := snapshot.Pane(*run.PaneID)
	return found && !inWorkerTab(tabs, pane.TabID)
}

// retractEveryStall undoes the check's own past assertions when the check
// is switched off.
//
// Off means the scheduler stops ASSERTING a stall, not that its last
// assertion becomes permanent. This fact is inferred rather than reported,
// which is why there is deliberately no `stalled --clear` verb: it
// retracts itself on the next tick. The marker is not run-local, it sits
// on both tab names, so one nobody can retract makes the whole fleet look
// like it needs attention. No pane is read on this path: turning the check
// off still stops every dump, which is the other half of what "off" has to
// mean.
func (s *Scheduler) retractEveryStall(board model.Board, report *TickReport) error {
	active := board.Active()
	sortRuns(active)
	for _, run := range active {
		if err := s.clearStall(run, "stall detection is turned off", report); err != nil {
			return err
		}
	}
	return nil
}

// confirmStalls samples each candidate twice, settle seconds apart.
//
// When a candidate has a matching <runDir>/worker-heartbeat.json for its
// current spawn token, it samples the structured heartbeat before and after
// settle without calling Mux.DumpScreen: advancing event_seq / last_event_at /
// state_digest clears stall suspicion, rate_limited drives provider holds via
// observePaneRateLimit, and an unchanged state_digest confirms the stall.
// Candidates without a matching heartbeat fall back to Mux.DumpScreen.
//
// One sleep for the whole batch rather than one per pane, and only when
// something is already past the grace — on a healthy fleet this phase
// never sleeps at all.
func (s *Scheduler) confirmStalls(candidates []stallCandidate, settle float64, report *TickReport) error {
	beforeHB := make(map[string]worker.ACPHeartbeat, len(candidates))
	beforeScreen := make(map[string]string, len(candidates))
	for _, c := range candidates {
		if hb, ok := s.readMatchingHeartbeat(c.run); ok {
			beforeHB[c.run.RunID] = hb
			continue
		}
		if screen := s.dump(c.run, report); screen != nil {
			beforeScreen[c.run.RunID] = *screen
		}
	}
	if len(beforeHB) == 0 && len(beforeScreen) == 0 {
		return nil
	}
	s.Sleep(settle)
	for _, c := range candidates {
		if firstHB, hasHB := beforeHB[c.run.RunID]; hasHB {
			secondHB, ok := s.readMatchingHeartbeat(c.run)
			if !ok {
				continue
			}
			// A heartbeat reporting rate_limited holds the run's provider
			// without scraping the screen or calling budget.ClassifyScreen.
			s.observeHeartbeatRateLimit(c.run, secondHB, report)
			if heartbeatAdvanced(firstHB, secondHB) {
				if err := s.clearStall(c.run, "its worker heartbeat is advancing again", report); err != nil {
					return err
				}
				continue
			}
			if c.run.Stalled {
				continue // already recorded; nothing has changed
			}
			quiet := roundHalfEven(c.quiet)
			reason := c.heartbeatReason(quiet, settle)
			if err := s.recordStall(c.run, quiet, reason, heartbeatStateDigest(secondHB), report); err != nil {
				return err
			}
			continue
		}
		first, sampled := beforeScreen[c.run.RunID]
		if !sampled {
			continue
		}
		second := s.dump(c.run, report)
		if second == nil {
			continue
		}
		if first != *second {
			if err := s.clearStall(c.run, "its pane is repainting again", report); err != nil {
				return err
			}
			continue
		}
		// A screen frozen on a harness HTTP 429 holds the run's provider
		// (providerhold.go), stalled already or not.
		s.observePaneScreen(c.run, *second, report)
		if c.run.Stalled {
			continue // already recorded; nothing has changed
		}
		// Rounded, not truncated: this lands in a permanent journal entry
		// and in the sentence a human reads, and int() always reports
		// less silence than there was.
		quiet := roundHalfEven(c.quiet)
		reason := c.reason(quiet, settle)
		// *second, not first: they are guaranteed EQUAL at this point (the
		// `first != *second` branch above already returned otherwise), so
		// hashing either name is byte-identical here. *second is kept
		// because it is the value this branch's own name for "the current
		// screen" is built from, matching the comment on RUN_STALLED's
		// digest field below.
		if err := s.recordStall(c.run, quiet, reason, *second, report); err != nil {
			return err
		}
	}
	return nil
}

// recordStall journals run.stalled and adds the stalled action to report.
func (s *Scheduler) recordStall(run model.RunState, quiet int64, reason, digestInput string, report *TickReport) error {
	paneID := ""
	if run.PaneID != nil {
		paneID = *run.PaneID
	}
	digest := sha256.Sum256([]byte(digestInput))
	if _, err := s.Store.Record(run.RunID, events.RunStalled, map[string]any{
		"reason":        reason,
		"pane_id":       paneID,
		"quiet_seconds": quiet,
		// So two stalls can be told apart across a clear: the same
		// digest means the same frozen screen or heartbeat state. Only ever
		// compared with another digest produced the same way in this same
		// process, so it has to be self-consistent, not portable.
		"digest": hex.EncodeToString(digest[:])[:StallDigestChars],
	}, events.ActorScheduler); err != nil {
		return err
	}
	report.Add("stalled", run.RunID, reason)
	return nil
}

// readMatchingHeartbeat reads run's worker-heartbeat.json when run carries a
// spawn token and the heartbeat is valid and stamped with that same token.
// A missing, unreadable, or stale-spawn heartbeat returns false.
func (s *Scheduler) readMatchingHeartbeat(run model.RunState) (worker.ACPHeartbeat, bool) {
	if run.RunID == "" || run.SpawnToken == "" {
		return worker.ACPHeartbeat{}, false
	}
	hb, err := worker.ReadACPHeartbeat(s.Config.RunDir(run.RunID))
	if err != nil || hb.Spawn != run.SpawnToken {
		return worker.ACPHeartbeat{}, false
	}
	return hb, true
}

// heartbeatStateDigest returns hb.StateDigest when populated, else computes it
// from hb's progress fields.
func heartbeatStateDigest(hb worker.ACPHeartbeat) string {
	if hb.StateDigest != "" {
		return hb.StateDigest
	}
	return hb.ComputeStateDigest()
}

// heartbeatAdvanced reports whether an ACP worker's heartbeat moved forward
// across the settle window (advancing event_seq, updated last_event_at, or a
// changed state_digest).
func heartbeatAdvanced(before, after worker.ACPHeartbeat) bool {
	if after.EventSeq > before.EventSeq {
		return true
	}
	if after.LastEventAt != before.LastEventAt {
		return true
	}
	return heartbeatStateDigest(before) != heartbeatStateDigest(after)
}

// dump is a pane's screen, or nil with the failure reported.
//
// Never fatal, for the same reason briefing is not. A pane that vanished
// between the snapshot and now does NOT come through here as a failure:
// zellij exits 0 and prints a newline for a well-formed id whose pane is
// gone (modelled by zellij.Fake's Vanished/unknown-id branch of
// DumpScreen). This path is the genuinely unexpected one — a non-zero
// exit — which is worth a tick error but never worth abandoning the rest
// of the phase for.
func (s *Scheduler) dump(run model.RunState, report *TickReport) *string {
	paneID := ""
	if run.PaneID != nil {
		paneID = *run.PaneID
	}
	screen, err := s.Mux.DumpScreen(paneID)
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: could not read pane %s: %v", run.RunID, paneID, err))
		return nil
	}
	return &screen
}

// clearStall retracts a stall. A no-op unless one is actually recorded.
func (s *Scheduler) clearStall(run model.RunState, reason string, report *TickReport) error {
	if !run.Stalled {
		return nil
	}
	if _, err := s.Store.Record(run.RunID, events.RunUnstalled,
		map[string]any{"reason": reason}, events.ActorScheduler); err != nil {
		return err
	}
	report.Add("unstalled", run.RunID, reason)
	return nil
}

// quietFor is seconds since anything proved the agent in this pane alive,
// or nil when no timestamp parses.
//
// The latest of the pane's own last journal line, the moment its wrapper
// process started, and the moment this run was attached to the pane it
// currently holds — a fresh pane has said nothing yet and must not be
// judged on a clock inherited from the last one. nil never guesses in the
// direction of a false marker: the caller journals the reason it
// retracted a stall, and "no readable clock" and "the agent just
// journalled something" are not the same sentence to write permanently
// into a run's history.
func (s *Scheduler) quietFor(run model.RunState) *float64 {
	var latest time.Time
	found := false
	for _, ts := range [3]string{run.StartedAt, run.LastWorkerEventTS, run.PaneAttachedAt} {
		parsed, ok := events.ParseTS(ts)
		if !ok {
			continue
		}
		if !found || parsed.After(latest) {
			latest = parsed
			found = true
		}
	}
	if !found {
		return nil
	}
	quiet := math.Max(0, totalSeconds(s.Clock(), latest))
	return &quiet
}

// roundHalfEven rounds to the nearest integer, ties rounding to EVEN
// ("banker's rounding") — not math.Round, which rounds every tie away from
// zero (2.5 rounds to 2 here, 3 under math.Round).
//
// A tie is only reachable in the FIRST place because quiet_seconds
// ordinarily carries sub-millisecond noise from a real wall clock; a test
// driving a fixed Clock can land exactly on one, and this function has to
// answer the same way regardless of which situation produced it.
func roundHalfEven(x float64) int64 {
	floor := math.Floor(x)
	diff := x - floor
	switch {
	case diff < 0.5:
		return int64(floor)
	case diff > 0.5:
		return int64(floor) + 1
	default:
		if math.Mod(floor, 2) == 0 {
			return int64(floor)
		}
		return int64(floor) + 1
	}
}

// generalFloat formats x in General format: 6 significant
// digits, trailing zeros and a bare trailing point stripped, switching to
// exponential notation outside [1e-4, 1e6) — which Go's strconv.FormatFloat
// with the 'g' verb and precision 6 produces over every
// value reachable here: config.Stall.SettleSeconds is refused at load when
// negative or non-finite (config.Stall's own doc comment), so this call
// site never sees a signed zero or a non-finite (whose 'g' spellings are
// "0"/"+Inf"/"NaN").
func generalFloat(x float64) string {
	return strconv.FormatFloat(x, 'g', 6, 64)
}
