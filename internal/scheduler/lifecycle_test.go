// Method-level rows for phases 9 and 10: dead workers, release/block, reap.
//
// Every ordering claim in these tests is proven by observing the SEQUENCE
// of journal events and `bd` calls a scripted beads double records — not
// by re-reading the source and asserting it "looks right" — because ordering is the property most easily tested in a way that could
// not catch it. These rows stay at the method level, on the same fake
// substrate the watch-phase tests use.
package scheduler

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"github.com/tehomio/lotan/internal/terminate"
	"github.com/tehomio/lotan/internal/zellij"
)

const (
	lcRunID  = "tevel-run-1"
	lcBeadID = "tevel-bead-1"
	lcPaneID = "terminal_dead"
	// lcTraceHex is the fixed trace id lifecycleSpawnRun seeds into run.claimed.
	lcTraceHex = "fedcba9876543210fedcba9876543210"
)

// lifecycleAssertRunSpan checks the one run span a finished lcRunID session
// must have emitted. Presence plus the bead id IS the content check: a
// finishSession that runs after the archive reads no journal (journal.Read
// returns nil, nil for a missing file) and emits no span at all.
func lifecycleAssertRunSpan(t *testing.T, rec *telemetrytest.Recorder, outcome string) {
	t.Helper()
	tid, err := trace.TraceIDFromHex(lcTraceHex)
	if err != nil {
		t.Fatal(err)
	}
	spans := sessCoreRunSpans(rec, tid)
	if len(spans) != 1 {
		t.Fatalf("run spans for trace %s = %d, want exactly 1 (a post-archive finish emits none)", lcTraceHex, len(spans))
	}
	sp := spans[0]
	if sp.SpanContext.SpanID() != telemetry.DeriveSpanID(tid, telemetry.IdentityRun) {
		t.Errorf("run span id = %s, want DeriveSpanID(T, run)", sp.SpanContext.SpanID())
	}
	for key, want := range map[string]string{
		"tevel.session.outcome": outcome,
		"tevel.bead.id":         lcBeadID,
	} {
		if got := sessCoreAttr(sp, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	for _, attr := range sp.Attributes {
		if string(attr.Key) == "tevel.domain" {
			t.Error("run span carries retired domain")
		}
	}
	if !sp.EndTime.After(sp.StartTime) {
		t.Errorf("run span End %v is not after Start %v", sp.EndTime, sp.StartTime)
	}
}

// -- test helpers -----------------------------------------------------

// lifecycleBeads wraps beads.Fake to script a Release/Block/StatusOf
// REFUSAL per call. The standing beads.Fake (internal/beads/fake.go,
// another arm's file, not owned here) has no such hook — ClaimError is the
// only scriptable failure it carries, and its StatusOf never errors at all
// — so this package's own ordering tests build a small local double
// instead of widening that shared fake.
type lifecycleBeads struct {
	*beads.Fake
	ReleaseErr error
	BlockErr   error
	StatusErr  error
}

func (b *lifecycleBeads) Release(id, reason string) error {
	if b.ReleaseErr != nil {
		return b.ReleaseErr
	}
	return b.Fake.Release(id, reason)
}

func (b *lifecycleBeads) Block(id, reason string) error {
	if b.BlockErr != nil {
		return b.BlockErr
	}
	return b.Fake.Block(id, reason)
}

// StatusOf models a `bd show` that could not be answered at all — an
// outage, not a status. It returns the EMPTY string alongside the error,
// which is what a failed CLI read leaves in the variable, so a caller that
// ignored the error would go on to classify "" rather than a real status.
func (b *lifecycleBeads) StatusOf(id string) (string, error) {
	if b.StatusErr != nil {
		return "", b.StatusErr
	}
	return b.Fake.StatusOf(id)
}

// lifecycleZellij wraps zellij.Fake to script a ClosePane FAILURE, and to
// record the ClosePane calls that were actually made.
//
// The standing zellij.Fake (internal/zellij/fake*.go, another arm's files,
// not owned here) can fail a dump and a rename but never a close, so the
// one branch in closeRunPane that turns a terminate.ReleasePane error into
// a report line is unreachable through it. CloseCalls exists purely as a
// fixture-honesty channel: it proves the fallback path was reached, so the
// error assertion is not being made about a branch nothing entered.
type lifecycleZellij struct {
	*zellij.Fake
	ClosePaneErr error
	CloseCalls   []string
}

func (z *lifecycleZellij) ClosePane(paneID, restoreFocusTo string) error {
	z.CloseCalls = append(z.CloseCalls, paneID)
	if z.ClosePaneErr != nil {
		return z.ClosePaneErr
	}
	return z.Fake.ClosePane(paneID, restoreFocusTo)
}

// lifecycleClock is an injectable, manually-advanced clock shared by the
// Scheduler and its Store, so a test can put a worker's exit outside the
// dead-worker grace deterministically rather than sleeping.
type lifecycleClock struct{ now time.Time }

func (c *lifecycleClock) at() time.Time { return c.now }

func newLifecycleScheduler(t *testing.T, beadsClient beads.Client) (*Scheduler, config.Config, *store.Store, *lifecycleClock) {
	t.Helper()
	cfg := config.DefaultConfig(t.TempDir())
	clk := &lifecycleClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	st := store.New(cfg, clk.at)
	s := New(Options{
		Config: cfg,
		Mux:    adaptFake(zellij.NewFake()),
		Beads:  beadsClient,
		Github: github.NewFake(),
		Store:  st,
		Clock:  clk.at,
		// fakeKill models the wrapper; the tie is proven in release_tie_test.go.
		Tied: func(int64, string) bool { return true },
	})
	return s, cfg, st, clk
}

// lifecycleSpawnRun seeds a claimed-and-spawned run: claimed for beadID,
// attached to paneID (as far as the journal is concerned — the fake
// zellij session needs its own pane added separately, see
// lifecycleAttachPane), with no worker exit recorded yet.
func lifecycleSpawnRun(t *testing.T, st *store.Store, runID, beadID, paneID string) {
	t.Helper()
	if _, err := st.Record(runID, events.RunClaimed,
		map[string]any{"bead": beadID, "domain": "rust", "trace_id": lcTraceHex}, events.ActorScheduler); err != nil {
		t.Fatalf("seed claim: %v", err)
	}
	if _, err := st.Record(runID, events.RunSpawned,
		map[string]any{"pane_id": paneID}, events.ActorScheduler); err != nil {
		t.Fatalf("seed spawn: %v", err)
	}
}

// lcWorkerTabID is the id of the worker tab lifecycleAttachPane puts panes in.
const lcWorkerTabID = 901

// lifecycleAttachPane adds a real pane to the scheduler's fake zellij
// session (Panes.Set rather than AddPane, because these tests need a
// SPECIFIC id matching the one already journalled by RunSpawned — AddPane
// only ever mints a fresh one) and returns a snapshot that contains it.
func lifecycleAttachPane(t *testing.T, s *Scheduler, paneID, title string) multiplexer.Snapshot {
	t.Helper()
	fake := fakeOf(t, s)
	// The pane lives in the fleet's worker tab: closeRunPane acts only on a
	// worker pane (IsWorkerPane).
	tabName := "Agentic" + s.Config.Zellij.SlavesTabSuffix
	fake.PutTab(zellij.TabInfo{TabID: lcWorkerTabID, Name: tabName})
	fake.PutPane(zellij.PaneInfo{PaneID: paneID, Title: title, IsSelectable: true,
		TabID: lcWorkerTabID, TabName: tabName})
	snap, err := s.Mux.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	return snap
}

// lifecyclePaneGone reports whether paneID is absent from a FRESH snapshot
// of s's session — the only honest way to check a pane was actually
// released, as against merely recording that a release was attempted.
func lifecyclePaneGone(t *testing.T, s *Scheduler, paneID string) bool {
	t.Helper()
	snap, err := s.Mux.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	_, ok := snap.Pane(paneID)
	return !ok
}

// lifecycleRunDirExists reports whether runID's directory is still under
// runs/ — false once archiveRun has moved it out.
//
// Checked with os.Stat on the directory itself, NOT journal.Read's error
// return: journal.Read treats a missing file as "no journal, nil error"
// (its own doc comment — "A MISSING FILE IS NOT AN ERROR"), so it cannot
// tell "archived away" from "never had one" and would make this helper
// report a moved run as still present.
func lifecycleRunDirExists(t *testing.T, cfg config.Config, runID string) bool {
	t.Helper()
	_, err := os.Stat(cfg.RunDir(runID))
	return err == nil
}

// lifecycleDeadWorkerFixture builds a scheduler with one run (lcRunID /
// lcBeadID / lcPaneID) whose worker has exited and whose quiet time
// exceeds the default guardrails.dead_worker_grace_seconds (120s) — the
// state every checkDeadWorkers/releaseDeadWorker test in this file starts
// from. Give exactly one of exitCode or failure.
func lifecycleDeadWorkerFixture(
	t *testing.T, beadsClient beads.Client, exitCode *int64, failure string,
) (s *Scheduler, cfg config.Config, st *store.Store, snap multiplexer.Snapshot) {
	t.Helper()
	s, cfg, st, clk := newLifecycleScheduler(t, beadsClient)
	lifecycleSpawnRun(t, st, lcRunID, lcBeadID, lcPaneID)
	snap = lifecycleAttachPane(t, s, lcPaneID, "worker")
	if failure != "" {
		if _, err := st.Record(lcRunID, events.WorkerFailed,
			map[string]any{"error": failure}, events.ActorWorker); err != nil {
			t.Fatalf("seed worker failure: %v", err)
		}
	} else {
		if _, err := st.Record(lcRunID, events.WorkerFinished,
			map[string]any{"exit_code": *exitCode}, events.ActorWorker); err != nil {
			t.Fatalf("seed worker finish: %v", err)
		}
	}
	clk.now = clk.now.Add(200 * time.Second) // past the 120s default grace
	return s, cfg, st, snap
}

// -- quietSinceExit -----------------------------------------------------

func TestLifecycleQuietSinceExitUnreadableTimestampIsNil(t *testing.T) {
	s, _, _, _ := newLifecycleScheduler(t, beads.NewFake())
	run := model.RunState{LastWorkerEventTS: "not a timestamp"}

	if got := s.quietSinceExit(run); got != nil {
		t.Errorf("quietSinceExit = %v, want nil for an unreadable stamp", *got)
	}
}

// -- checkDeadWorkers -----------------------------------------------------

func TestLifecycleCheckDeadWorkersGraceZeroDisablesThePhase(t *testing.T) {
	s, _, st, snap := lifecycleDeadWorkerFixture(t, beads.NewFake(), nil, "boom")
	s.Config.Guardrails.DeadWorkerGraceSeconds = 0
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	report := &TickReport{}

	if err := s.checkDeadWorkers(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("checkDeadWorkers: %v", err)
	}
	if len(report.Actions) != 0 || len(report.Errors) != 0 {
		t.Errorf("report = %+v/%+v, want a no-op with the grace off", report.Actions, report.Errors)
	}
}

func TestLifecycleCheckDeadWorkersSkipsAPaneMissingFromTheSnapshot(t *testing.T) {
	s, _, st, _ := lifecycleDeadWorkerFixture(t, beads.NewFake(), nil, "boom")
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	// A genuinely empty snapshot, unlike the fixture's own (which has the
	// pane): the board still believes the pane is there, but THIS snapshot
	// says it is gone.
	report := &TickReport{}

	if err := s.checkDeadWorkers(board, multiplexer.Snapshot{}, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("checkDeadWorkers: %v", err)
	}
	if len(report.Actions) != 0 || len(report.Errors) != 0 {
		t.Errorf("report = %+v/%+v, want a no-op — a pane absent from THIS snapshot is revive's business",
			report.Actions, report.Errors)
	}
}

// TestLifecycleCheckDeadWorkersSkipsAnExemptRun's fixture is built inline,
// NOT with lifecycleDeadWorkerFixture, and the clock is advanced a SECOND
// time after the exemption is seeded — both deliberate.
//
// The simpler shape (a single lifecycleDeadWorkerFixture + one
// RunExhausted seed) is unfalsifiable: the
// exhausted event is recorded with ActorWorker, so the apply preamble
// moves LastWorkerEventTS forward to that event's own (fresh) timestamp —
// which lands the run back INSIDE the grace window from that new mark.
// So the grace clause ALSO skips this run, silently, and deleting the
// DeadWorkerExempt guard went completely undetected: two guards were
// skipping the same run, and killing either one alone left the other
// standing. The second clk.now advance below re-exceeds the grace from
// the exhausted event's own timestamp, so DeadWorkerExempt is the ONLY
// thing left standing between this run and a release — which the two
// t.Fatalf fixture guards confirm directly rather than assuming.
func TestLifecycleCheckDeadWorkersSkipsAnExemptRun(t *testing.T) {
	s, _, st, clk := newLifecycleScheduler(t, beads.NewFake())
	lifecycleSpawnRun(t, st, lcRunID, lcBeadID, lcPaneID)
	snap := lifecycleAttachPane(t, s, lcPaneID, "worker")
	if _, err := st.Record(lcRunID, events.WorkerFailed,
		map[string]any{"error": "boom"}, events.ActorWorker); err != nil {
		t.Fatalf("seed worker failure: %v", err)
	}
	clk.now = clk.now.Add(200 * time.Second) // past the 120s default grace
	if _, err := st.Record(lcRunID, events.RunExhausted,
		map[string]any{"reason": "gave up"}, events.ActorWorker); err != nil {
		t.Fatalf("seed exhausted: %v", err)
	}
	clk.now = clk.now.Add(200 * time.Second) // past grace AGAIN, from the exhausted event's own mark
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	run := board.Runs[lcRunID]
	if DeadWorkerExempt(run) == "" {
		t.Fatal("fixture is not set up: an exhausted run must read as exempt")
	}
	if quiet := s.quietSinceExit(run); quiet == nil || *quiet < 120 {
		t.Fatalf("fixture is not set up: quietSinceExit = %v, want >= 120 — otherwise the grace "+
			"clause alone would skip this run and mask the exemption this test exists to prove", quiet)
	}
	report := &TickReport{}

	if err := s.checkDeadWorkers(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("checkDeadWorkers: %v", err)
	}
	if len(report.Actions) != 0 || len(report.Errors) != 0 {
		t.Errorf("report = %+v/%+v, want a no-op for an exempt (exhausted) run", report.Actions, report.Errors)
	}
}

// TestLifecycleCheckDeadWorkersNeverReleasesALiveWorker pins the
// `if !run.WorkerExited() { continue }` clause (deadworkers.go) in
// isolation: a worker.phase report is a live sign of life — WorkerExited
// stays false — but it still moves LastWorkerEventTS, so quiet legitimately
// exceeds the grace. Deleting the WorkerExited guard releases an agent
// 200 seconds into a long tool call, mid-sentence.
func TestLifecycleCheckDeadWorkersNeverReleasesALiveWorker(t *testing.T) {
	s, _, st, clk := newLifecycleScheduler(t, beads.NewFake())
	lifecycleSpawnRun(t, st, lcRunID, lcBeadID, lcPaneID)
	snap := lifecycleAttachPane(t, s, lcPaneID, "worker")
	if _, err := st.Record(lcRunID, events.WorkerPhase,
		map[string]any{"phase": "mid-long-tool-call"}, events.ActorWorker); err != nil {
		t.Fatalf("seed worker phase: %v", err)
	}
	clk.now = clk.now.Add(200 * time.Second) // past the 120s default grace
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	run := board.Runs[lcRunID]
	if run.WorkerExited() {
		t.Fatal("fixture is not set up: a worker.phase report must not read as an exit")
	}
	report := &TickReport{}

	if err := s.checkDeadWorkers(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("checkDeadWorkers: %v", err)
	}
	if len(report.Actions) != 0 || len(report.Errors) != 0 {
		t.Errorf("report = %+v/%+v, want a no-op — a live worker must never be released", report.Actions, report.Errors)
	}
}

// TestLifecycleCheckDeadWorkersRespectsTheGrace pins the `*quiet < *grace`
// comparison in isolation: a worker that exited only ONE second ago
// satisfies every other clause (not lost, pane present, exited, not
// exempt) — the grace comparison is the only thing standing between it
// and a release: dropping the comparison releases a worker that exited a
// second ago.
func TestLifecycleCheckDeadWorkersRespectsTheGrace(t *testing.T) {
	s, _, st, clk := newLifecycleScheduler(t, beads.NewFake())
	lifecycleSpawnRun(t, st, lcRunID, lcBeadID, lcPaneID)
	snap := lifecycleAttachPane(t, s, lcPaneID, "worker")
	if _, err := st.Record(lcRunID, events.WorkerFailed,
		map[string]any{"error": "boom"}, events.ActorWorker); err != nil {
		t.Fatalf("seed worker failure: %v", err)
	}
	clk.now = clk.now.Add(time.Second) // one second past exit — well inside the 120s default grace
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	run := board.Runs[lcRunID]
	if quiet := s.quietSinceExit(run); quiet == nil || *quiet >= 120 {
		t.Fatalf("fixture is not set up: quietSinceExit = %v, want a small value under the 120s grace", quiet)
	}
	report := &TickReport{}

	if err := s.checkDeadWorkers(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("checkDeadWorkers: %v", err)
	}
	if len(report.Actions) != 0 || len(report.Errors) != 0 {
		t.Errorf("report = %+v/%+v, want a no-op — a worker one second past exit is still inside the grace",
			report.Actions, report.Errors)
	}
}

// TestLifecycleCheckDeadWorkersSkipsARunWhoseSpawnNeverRecordedAPaneID pins
// the `run.PaneID == nil ||` half of the skip clause's first OR chain, in
// isolation from its `run.Lost ||` sibling (pinned above by
// TestLifecycleCheckDeadWorkersSkipsALostRunEvenWithAPaneIDStillOnRecord).
// Unlike that test, this shape does not need a post-fold override: an EMPTY
// pane_id on RunSpawned already folds to PaneID == nil (foldRunSpawned,
// internal/model/fold.go:260-264, leaves state.Lost as the false the same
// fold sets a line later), so a real RunClaimed -> RunSpawned{pane_id:""} ->
// WorkerFailed replay produces Active=true, Lost=false, PaneID=nil,
// WorkerExited()=true directly — the case a wrapper that crashed before
// ever reporting a pane id actually leaves behind.
//
// The mutant this exists to kill is deleting just the `run.PaneID == nil`
// clause: with only `run.Lost ||` guarding this run, Lost is false, so
// execution falls through to `snapshot.Pane(*run.PaneID)` and panics on the
// nil dereference. The clause is not redundant with its Lost sibling; it is
// the only thing standing between this run and that panic.
func TestLifecycleCheckDeadWorkersSkipsARunWhoseSpawnNeverRecordedAPaneID(t *testing.T) {
	s, _, st, clk := newLifecycleScheduler(t, beads.NewFake())
	if _, err := st.Record(lcRunID, events.RunClaimed,
		map[string]any{"bead": lcBeadID, "domain": "rust"}, events.ActorScheduler); err != nil {
		t.Fatalf("seed claim: %v", err)
	}
	if _, err := st.Record(lcRunID, events.RunSpawned,
		map[string]any{"pane_id": ""}, events.ActorScheduler); err != nil {
		t.Fatalf("seed spawn with no pane id: %v", err)
	}
	if _, err := st.Record(lcRunID, events.WorkerFailed,
		map[string]any{"error": "boom"}, events.ActorWorker); err != nil {
		t.Fatalf("seed worker failure: %v", err)
	}
	clk.now = clk.now.Add(200 * time.Second) // past the 120s default grace

	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	run, ok := board.Runs[lcRunID]
	if !ok {
		t.Fatal("fixture is not set up: lcRunID missing from the board")
	}
	// Fixture honesty: PaneID must be the ONLY skip-clause condition this
	// run satisfies, or an unrelated clause could produce the same no-op and
	// this test would prove nothing.
	if run.PaneID != nil {
		t.Fatalf("fixture is not set up: PaneID = %q, want nil — an empty RunSpawned "+
			"pane_id must not fold to a pane", *run.PaneID)
	}
	if run.Lost {
		t.Fatal("fixture is not set up: run must not be Lost, or it would share the " +
			"Lost clause's coverage instead of isolating PaneID's")
	}
	if !run.WorkerExited() {
		t.Fatal("fixture is not set up: WorkerFailed must read as an exit")
	}
	report := &TickReport{}

	// No pane to attach: PaneID is nil, so a correct implementation never
	// reaches snapshot.Pane — an empty snapshot is the honest fixture here,
	// not an oversight.
	if err := s.checkDeadWorkers(board, multiplexer.Snapshot{}, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("checkDeadWorkers: %v", err)
	}
	if len(report.Actions) != 0 || len(report.Errors) != 0 {
		t.Errorf("report = %+v/%+v, want a no-op — a run whose spawn never recorded a "+
			"pane id must never be released", report.Actions, report.Errors)
	}
}

// TestLifecycleCheckDeadWorkersReportsAnUnanswerableStatusReRead pins the
// `if err != nil` arm on checkDeadWorkers' decision-time re-read
// (deadworkers.go's `s.Beads.StatusOf(run.BeadID)`), which the three
// branches of TestLifecycleCheckDeadWorkersStatusTrichotomy below leave
// untouched — every one of them answers the re-read successfully.
//
// The mutant this exists to kill is `if err != nil && false`: `bd` is
// down, status comes back "", and the run falls through to the
// somebody-else-parked-it branch, which reports
//
//	its worker exited but the bead is '', not open — …
//
// instead of the outage the operator actually has to fix. Both outcomes
// fail safe (nothing is released either way), so ONLY the exact text
// discriminates them — a kind check, an error count, or "the run was not
// released" is satisfied by the mutant too.
func TestLifecycleCheckDeadWorkersReportsAnUnanswerableStatusReRead(t *testing.T) {
	fakeBeads := &lifecycleBeads{Fake: beads.NewFake(), StatusErr: errors.New("bd is down")}
	s, _, st, snap := lifecycleDeadWorkerFixture(t, fakeBeads, nil, "boom")
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	run, ok := board.Runs[lcRunID]
	if !ok {
		t.Fatal("fixture is not set up: lcRunID missing from the board")
	}
	// Fixture honesty: the re-read must be the LAST thing standing between
	// this run and a release, or an earlier `continue` would produce the
	// same silence and the assertion below would prove nothing.
	if run.Lost || run.PaneID == nil || !run.WorkerExited() || DeadWorkerExempt(run) != "" {
		t.Fatalf("fixture is not set up: run = %+v, want a live-pane, exited, non-exempt release candidate", run)
	}
	if quiet := s.quietSinceExit(run); quiet == nil || *quiet < 120 {
		t.Fatalf("fixture is not set up: quietSinceExit = %v, want >= the 120s grace — otherwise "+
			"the grace clause skips this run and the re-read is never reached", quiet)
	}
	report := &TickReport{}

	if err := s.checkDeadWorkers(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("checkDeadWorkers: %v", err)
	}

	want := fmt.Sprintf("%s: could not confirm the bead is still open before releasing it: bd is down", lcRunID)
	if len(report.Errors) != 1 || report.Errors[0] != want {
		t.Errorf("report.Errors = %q, want [%q] — an unanswerable re-read must be reported as an "+
			"outage, not misclassified as a status somebody parked", report.Errors, want)
	}
	if len(report.Actions) != 0 {
		t.Errorf("report.Actions = %+v, want none — nothing may be acted on without a confirmed status", report.Actions)
	}
	if lifecyclePaneGone(t, s, lcPaneID) {
		t.Error("the pane was closed even though the bead's status could not be confirmed")
	}
}

func TestLifecycleCheckDeadWorkersStatusTrichotomy(t *testing.T) {
	t.Run("a closed bead is confirmed and marked, not released", func(t *testing.T) {
		fake := beads.NewFake()
		fake.Statuses[lcBeadID] = "closed"
		s, _, st, snap := lifecycleDeadWorkerFixture(t, fake, nil, "boom")
		board, err := st.LoadBoard()
		if err != nil {
			t.Fatalf("LoadBoard: %v", err)
		}
		report := &TickReport{}

		if err := s.checkDeadWorkers(board, snap, lcWorkerTabs(), nil, report); err != nil {
			t.Fatalf("checkDeadWorkers: %v", err)
		}
		if len(report.Actions) == 0 || report.Actions[0].Kind != "bead-closed" {
			t.Fatalf("report.Actions = %+v, want a leading bead-closed action", report.Actions)
		}
		for _, a := range report.Actions {
			if a.Kind == "released-dead-worker" {
				t.Errorf("a closed bead must not be released, got %+v", a)
			}
		}
	})

	t.Run("a status neither satisfied nor workable is reported verbatim and left alone", func(t *testing.T) {
		fake := beads.NewFake()
		fake.Statuses[lcBeadID] = "blocked"
		s, _, st, snap := lifecycleDeadWorkerFixture(t, fake, nil, "boom")
		board, err := st.LoadBoard()
		if err != nil {
			t.Fatalf("LoadBoard: %v", err)
		}
		report := &TickReport{}

		if err := s.checkDeadWorkers(board, snap, lcWorkerTabs(), nil, report); err != nil {
			t.Fatalf("checkDeadWorkers: %v", err)
		}
		if len(report.Actions) != 0 {
			t.Errorf("report.Actions = %+v, want none — a parked status must not be acted on", report.Actions)
		}
		want := fmt.Sprintf(
			"%s: its worker exited but the bead is %q, not open — the scheduler will not "+
				"hand back a bead somebody else parked. Clear it, or %s release --run %s --keep-bead",
			lcRunID, "blocked", config.Program, lcRunID)
		if len(report.Errors) != 1 || report.Errors[0] != want {
			t.Errorf("report.Errors = %q, want [%q]", report.Errors, want)
		}
	})

	t.Run("an open bead proceeds to release", func(t *testing.T) {
		fake := beads.NewFake() // default status is "open"
		s, _, st, snap := lifecycleDeadWorkerFixture(t, fake, nil, "boom")
		board, err := st.LoadBoard()
		if err != nil {
			t.Fatalf("LoadBoard: %v", err)
		}
		report := &TickReport{}

		if err := s.checkDeadWorkers(board, snap, lcWorkerTabs(), nil, report); err != nil {
			t.Fatalf("checkDeadWorkers: %v", err)
		}
		found := false
		for _, a := range report.Actions {
			if a.Kind == "released-dead-worker" {
				found = true
			}
		}
		if !found {
			t.Errorf("report.Actions = %+v, want a released-dead-worker action", report.Actions)
		}
	})

	// The re-read status is normalised with BOTH
	// halves — trim and lowercase — and both matter. The three sub-tests above
	// feed statuses that are already stripped and already lowercase, so
	// each half survives alone:
	//
	//	normalised := strings.ToLower(strings.TrimSpace(status))   // pristine
	//	normalised := strings.ToLower(status)                      // green without this row
	//	normalised := strings.TrimSpace(status)                    // green without this row
	//
	// `bd` is a subprocess read, so a trailing newline is the ORDINARY
	// case, not an exotic one; dropping either half misfiles every such
	// status as "somebody else parked this bead" and turns both the
	// confirmed-closed short-circuit and the release into a report line
	// that needs a human.
	//
	// The parked row carries no mutant of its own — it lands on the same
	// branch under all three readings — and is here for the other half
	// of the contract: the message quotes the status VERBATIM, not the
	// normalised form.
	t.Run("the re-read status is stripped AND lowercased before it is classified", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status string
			// want is the report action kind expected, or "" for the
			// parked branch, which produces an error and no action.
			want string
		}{
			{name: "closed, shouted, newline-terminated", status: " CLOSED\n", want: "bead-closed"},
			{name: "open, shouted, newline-terminated", status: " OPEN\n", want: "released-dead-worker"},
			{name: "in_progress, title-cased, space-padded", status: "In_Progress ", want: "released-dead-worker"},
			{name: "in_review, title-cased, space-padded, still parked", status: "In_Review ", want: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Fixture honesty: the value class this row exists for
				// is "a status that actually NEEDS normalising". A
				// fixture that is already clean lands on the same branch
				// under every reading and proves nothing. Measured with
				// stdlib, independently of the code under test.
				if tc.status == strings.ToLower(strings.TrimSpace(tc.status)) {
					t.Fatalf("fixture is not set up: status %q is already normalised — this row "+
						"exists to exercise a status that is not", tc.status)
				}
				fake := beads.NewFake()
				fake.Statuses[lcBeadID] = tc.status
				s, _, st, snap := lifecycleDeadWorkerFixture(t, fake, nil, "boom")
				board, err := st.LoadBoard()
				if err != nil {
					t.Fatalf("LoadBoard: %v", err)
				}
				report := &TickReport{}

				if err := s.checkDeadWorkers(board, snap, lcWorkerTabs(), nil, report); err != nil {
					t.Fatalf("checkDeadWorkers: %v", err)
				}

				if tc.want == "" {
					if len(report.Actions) != 0 {
						t.Errorf("report.Actions = %+v, want none — %q normalises to a status "+
							"neither satisfied nor workable", report.Actions, tc.status)
					}
					want := fmt.Sprintf(
						"%s: its worker exited but the bead is %q, not open — the scheduler will not "+
							"hand back a bead somebody else parked. Clear it, or %s release --run %s --keep-bead",
						lcRunID, tc.status, config.Program, lcRunID)
					if len(report.Errors) != 1 || report.Errors[0] != want {
						t.Errorf("report.Errors = %q, want [%q] — the parked line quotes the status "+
							"VERBATIM, not its normalised form", report.Errors, want)
					}
					return
				}
				found := false
				for _, a := range report.Actions {
					if a.Kind == tc.want {
						found = true
					}
				}
				if !found {
					t.Errorf("report.Actions = %+v, want a %q action — %q normalises to %q",
						report.Actions, tc.want, tc.status, strings.ToLower(strings.TrimSpace(tc.status)))
				}
				if len(report.Errors) != 0 {
					t.Errorf("report.Errors = %q, want none — %q is a status the scheduler "+
						"understands once it is normalised", report.Errors, tc.status)
				}
			})
		}
	})
}

// -- releaseDeadWorker ordering -------------------------------------------

func TestLifecycleReleaseDeadWorkerReasonUsesTheExitCodeWhenPresent(t *testing.T) {
	code := int64(137)
	s, _, st, snap := lifecycleDeadWorkerFixture(t, beads.NewFake(), &code, "")
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	run := board.Runs[lcRunID]
	report := &TickReport{}

	if err := s.releaseDeadWorker(run, board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("releaseDeadWorker: %v", err)
	}

	found := false
	for _, a := range report.Actions {
		if a.Kind == "released-dead-worker" && strings.Contains(a.Detail, "exit code 137") {
			found = true
		}
	}
	if !found {
		t.Errorf("report.Actions = %+v, want a released-dead-worker detail naming exit code 137", report.Actions)
	}
}

// TestLifecycleReleaseDeadWorkerMeasuresBeforeArchiving proves the ORDER
// releaseDeadWorker's own doc comment claims ("Before the archive, exactly
// as in reap").
//
// A swap does NOT error: journal.Read's own doc comment says a missing
// file is not an error ("A MISSING FILE IS NOT AN ERROR" — see
// lifecycleRunDirExists above), so a post-move read just returns no
// records and finishSession emits no span at all, with no error anywhere.
// So this test checks the span's CONTENT (exactly one run span, with the
// bead id only the real journal carries) rather than the
// absence of a report error.
func TestLifecycleReleaseDeadWorkerMeasuresBeforeArchiving(t *testing.T) {
	rec := telemetrytest.Install(t) // before the scheduler: Telemetry defaults to Current
	s, _, st, snap := lifecycleDeadWorkerFixture(t, beads.NewFake(), nil, "boom")
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	run := board.Runs[lcRunID]
	report := &TickReport{Domain: "rust"}

	if err := s.releaseDeadWorker(run, board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("releaseDeadWorker: %v", err)
	}

	for _, e := range report.Errors {
		if strings.Contains(e, "could not read the journal to measure it") {
			t.Errorf("report.Errors contains %q — finishSession must run BEFORE the archive", e)
		}
	}
	lifecycleAssertRunSpan(t, rec, "released")
	archived := false
	for _, a := range report.Actions {
		if a.Kind == "archived" {
			archived = true
		}
	}
	if !archived {
		t.Errorf("report.Actions = %+v, want an archived action", report.Actions)
	}
}

func TestLifecycleReleaseDeadWorkerHandbackRefusedStopsBeforeArchive(t *testing.T) {
	fakeBeads := &lifecycleBeads{Fake: beads.NewFake(), ReleaseErr: errors.New("bd is down")}
	s, cfg, st, snap := lifecycleDeadWorkerFixture(t, fakeBeads, nil, "boom")
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	run := board.Runs[lcRunID]
	report := &TickReport{}

	if err := s.releaseDeadWorker(run, board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("releaseDeadWorker returned an error for a bd refusal, want nil: %v", err)
	}

	// The pane IS closed unconditionally, before the handback gate.
	if !lifecyclePaneGone(t, s, lcPaneID) {
		t.Error("the pane is still in the session; closeRunPane must run before the handback gate")
	}
	// Nothing archived: the run's journal is still in runs/, unmoved.
	if !lifecycleRunDirExists(t, cfg, lcRunID) {
		t.Error("the run's journal was archived despite a refused handback")
	}
	for _, a := range report.Actions {
		if a.Kind == "archived" {
			t.Errorf("report.Actions contains %+v, want no archived action", a)
		}
	}
	found := false
	for _, a := range report.Actions {
		if a.Kind == "released-dead-worker" && strings.Contains(a.Detail, "could NOT be handed back") {
			found = true
		}
	}
	if !found {
		t.Errorf("report.Actions = %+v, want a released-dead-worker action reporting the refusal", report.Actions)
	}
}

func TestLifecycleReleaseDeadWorkerBlockingPathClearsAttemptsAfterTheTally(t *testing.T) {
	fakeBeads := beads.NewFake()
	s, _, st, snap := lifecycleDeadWorkerFixture(t, fakeBeads, nil, "boom")
	// Two prior deaths on the scheduler journal — this one is the third,
	// meeting the default guardrails.dead_worker_attempts (3).
	for i := 0; i < 2; i++ {
		if _, err := st.Record(config.SchedulerRunID, events.BeadAttemptFailed,
			map[string]any{"bead": lcBeadID, "reason": "earlier death"}, events.ActorScheduler); err != nil {
			t.Fatalf("seed prior attempt %d: %v", i, err)
		}
	}
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if board.AttemptsFor(lcBeadID) != 2 {
		t.Fatalf("fixture is not set up: AttemptsFor(%s) = %d, want 2", lcBeadID, board.AttemptsFor(lcBeadID))
	}
	run := board.Runs[lcRunID]
	report := &TickReport{}

	if err := s.releaseDeadWorker(run, board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("releaseDeadWorker: %v", err)
	}

	if len(fakeBeads.Blocked) != 1 || fakeBeads.Blocked[0] != lcBeadID {
		t.Errorf("fakeBeads.Blocked = %v, want [%s] — the block must have committed", fakeBeads.Blocked, lcBeadID)
	}
	// The block note quotes the failure text (strconv.Quote), not bare: a
	// mutant that skipped the quoting would still say "Last exit: boom"
	// with no quotes.
	quotedFailure := false
	for _, e := range report.Errors {
		if strings.Contains(e, "Last exit: \"boom\"") {
			quotedFailure = true
		}
	}
	if !quotedFailure {
		t.Errorf("report.Errors = %v, want a block note quoting Last exit: \"boom\"", report.Errors)
	}

	records, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("read scheduler journal: %v", err)
	}
	failedAt, clearedAt, askedAt := -1, -1, -1
	var question map[string]any
	for i, r := range records {
		switch r.Event {
		case events.BeadAttemptFailed:
			failedAt = i // the LAST one — this death's own tally write
		case events.BeadAttemptsCleared:
			if clearedAt == -1 {
				clearedAt = i
			}
		case events.InputRequested:
			askedAt = i
			question = r.Data
		}
	}
	if failedAt == -1 || clearedAt == -1 {
		t.Fatalf("scheduler journal = %+v, want both a BeadAttemptFailed and a BeadAttemptsCleared", records)
	}
	if clearedAt < failedAt {
		t.Errorf("BeadAttemptsCleared (index %d) precedes this death's own BeadAttemptFailed (index %d)",
			clearedAt, failedAt)
	}
	// blockBead's own comment: "The question is raised either way" — this
	// is the committed side of that contract; the refused side is
	// TestLifecycleReleaseDeadWorkerStrandsWhenBlockIsRefused, below.
	if askedAt == -1 {
		t.Fatalf("scheduler journal = %+v, want an InputRequested event — a committed block must raise the question", records)
	}
	wantQID := blockQuestionID(lcBeadID, 3)
	if question["question_id"] != wantQID {
		t.Errorf("InputRequested question_id = %v, want %q", question["question_id"], wantQID)
	}

	after, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("reload board: %v", err)
	}
	if after.AttemptsFor(lcBeadID) != 0 {
		t.Errorf("AttemptsFor after the block = %d, want 0 (cleared)", after.AttemptsFor(lcBeadID))
	}
}

// notesContain reports whether any of notes contains substr.
func notesContain(notes []string, substr string) bool {
	for _, note := range notes {
		if strings.Contains(note, substr) {
			return true
		}
	}
	return false
}

func TestLifecycleReleaseDeadWorkerStrandsWhenBlockIsRefused(t *testing.T) {
	fakeBeads := &lifecycleBeads{Fake: beads.NewFake(), BlockErr: errors.New("bd is down")}
	s, cfg, st, snap := lifecycleDeadWorkerFixture(t, fakeBeads, nil, "boom")
	for i := 0; i < 2; i++ {
		if _, err := st.Record(config.SchedulerRunID, events.BeadAttemptFailed,
			map[string]any{"bead": lcBeadID, "reason": "earlier death"}, events.ActorScheduler); err != nil {
			t.Fatalf("seed prior attempt %d: %v", i, err)
		}
	}
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	before := board.AttemptsFor(lcBeadID)
	run := board.Runs[lcRunID]
	report := &TickReport{}

	if err := s.releaseDeadWorker(run, board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("releaseDeadWorker: %v", err)
	}

	// Nothing archived.
	if !lifecycleRunDirExists(t, cfg, lcRunID) {
		t.Error("the run's journal was archived despite a refused block")
	}
	for _, a := range report.Actions {
		if a.Kind == "archived" {
			t.Errorf("report.Actions contains %+v, want no archived action", a)
		}
	}
	// The refused-block note is corrected on the bead.
	if !notesContain(fakeBeads.Notes[lcBeadID], "was NOT set blocked") {
		t.Errorf("fakeBeads.Notes[%s] = %v, want a NOT-set-blocked correction", lcBeadID, fakeBeads.Notes[lcBeadID])
	}
	// The correction's remedy names the literal command (not just Program).
	wantRelease := "`shachar release --run " + lcRunID + "`"
	if !notesContain(fakeBeads.Notes[lcBeadID], wantRelease) {
		t.Errorf("fakeBeads.Notes[%s] = %v, want a remedy containing %s", lcBeadID, fakeBeads.Notes[lcBeadID], wantRelease)
	}
	// Release ends the parking episode and removes the label parking added (EndParking), so the
	// remedy is release alone: neither text sends a person to remove the label by hand.
	// It also says release leaves a needs-human label that was ALREADY on the bead (EndParking
	// removes only what parking added), so the pick-up claim is not unconditional.
	wantCorrection := "archives the run so the fleet can pick it up again (unless a " + ParkLabel +
		" label was already on the bead, which release leaves for you to remove). To keep it out of the queue"
	if !notesContain(fakeBeads.Notes[lcBeadID], wantCorrection) {
		t.Errorf("fakeBeads.Notes[%s] = %v, want a correction containing %q", lcBeadID, fakeBeads.Notes[lcBeadID], wantCorrection)
	}
	denyLabel := "bd label remove"
	if notesContain(fakeBeads.Notes[lcBeadID], denyLabel) {
		t.Errorf("fakeBeads.Notes[%s] = %v, want no %q instruction", lcBeadID, fakeBeads.Notes[lcBeadID], denyLabel)
	}
	runRecords, err := journal.Read(st.JournalPath(lcRunID))
	if err != nil {
		t.Fatalf("read run journal: %v", err)
	}
	foundDetail := false
	for _, r := range runRecords {
		if r.Event == events.RunBlocked {
			if reason, _ := r.Data["reason"].(string); strings.Contains(reason, wantRelease) {
				foundDetail = true
				wantDetail := wantRelease + " to hand it back and let the fleet retry it (unless a " + ParkLabel +
					" label was already on the bead, which release leaves for you to remove)"
				if !strings.HasSuffix(reason, wantDetail) || strings.Contains(reason, denyLabel) {
					t.Errorf("RunBlocked reason = %q, want it to end %q and not mention the %q", reason, wantDetail, denyLabel)
				}
			}
		}
	}
	if !foundDetail {
		t.Errorf("run journal = %+v, want a RunBlocked reason containing %s", runRecords, wantRelease)
	}
	// The RUN is held blocked instead — a fact `bd` never recorded.
	after, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("reload board: %v", err)
	}
	stranded, ok := after.Runs[lcRunID]
	if !ok || !stranded.Blocked {
		t.Errorf("run.Blocked = %v (ok=%v), want true", stranded.Blocked, ok)
	}
	// The tally is frozen at what it was before this death — the write
	// that would have counted it never runs on this path.
	if after.AttemptsFor(lcBeadID) != before {
		t.Errorf("AttemptsFor after a stranded block = %d, want unchanged at %d", after.AttemptsFor(lcBeadID), before)
	}
	// blockBead's own comment: "The question is raised either way ... a
	// `bd` that will not answer is precisely when a person is needed."
	// This is the refused side of that contract — the committed side is
	// TestLifecycleReleaseDeadWorkerBlockingPathClearsAttemptsAfterTheTally,
	// above. Guarding the InputRequested write behind `if blocked` (i.e.
	// skipping it on exactly this path) is the mutant this half exists to
	// kill: it is the ONLY producer of [NEEDS INPUT], so silently
	// skipping it here strands the fleet with nobody ever asked.
	records, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("read scheduler journal: %v", err)
	}
	askedAt := -1
	var question map[string]any
	for i, r := range records {
		if r.Event == events.InputRequested {
			askedAt = i
			question = r.Data
		}
	}
	if askedAt == -1 {
		t.Fatalf("scheduler journal = %+v, want an InputRequested event even though the block was refused", records)
	}
	wantQID := blockQuestionID(lcBeadID, 3)
	if question["question_id"] != wantQID {
		t.Errorf("InputRequested question_id = %v, want %q", question["question_id"], wantQID)
	}
}

func TestLifecycleReleaseDeadWorkerFoldsAnArchiveFailureToUnarchived(t *testing.T) {
	fakeBeads := beads.NewFake()
	s, cfg, st, snap := lifecycleDeadWorkerFixture(t, fakeBeads, nil, "boom")
	for i := 0; i < 2; i++ {
		if _, err := st.Record(config.SchedulerRunID, events.BeadAttemptFailed,
			map[string]any{"bead": lcBeadID, "reason": "earlier death"}, events.ActorScheduler); err != nil {
			t.Fatalf("seed prior attempt %d: %v", i, err)
		}
	}
	// Root-proof ENOTDIR: a FILE sits where the archive root should be a
	// directory, so archive.Move's MkdirAll fails identically for uid 0 and
	// any other uid.
	if err := os.WriteFile(cfg.ArchiveDir(), []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("seed archive_dir as a file: %v", err)
	}
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	run := board.Runs[lcRunID]
	report := &TickReport{}

	if err := s.releaseDeadWorker(run, board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("releaseDeadWorker: %v", err)
	}

	archiveErr := false
	for _, e := range report.Errors {
		if strings.Contains(e, "could not archive the dead run's journal") {
			archiveErr = true
		}
	}
	if !archiveErr {
		t.Errorf("report.Errors = %v, want an archive-failure line", report.Errors)
	}
	correction := false
	for _, note := range fakeBeads.Notes[lcBeadID] {
		if strings.Contains(note, "Nothing was written to") {
			correction = true
		}
	}
	if !correction {
		t.Errorf("fakeBeads.Notes[%s] = %v, want an archive-claim correction", lcBeadID, fakeBeads.Notes[lcBeadID])
	}
	// The tally still records the death, with UNARCHIVED as its journal.
	records, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("read scheduler journal: %v", err)
	}
	var archiveField any
	for _, r := range records {
		if r.Event == events.BeadAttemptFailed {
			archiveField = r.Data["archive"]
		}
	}
	if archiveField != Unarchived {
		t.Errorf("BeadAttemptFailed's archive field = %v, want %q", archiveField, Unarchived)
	}
	// Blocking still clears the tally even though the archive failed.
	after, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("reload board: %v", err)
	}
	if after.AttemptsFor(lcBeadID) != 0 {
		t.Errorf("AttemptsFor after the block = %d, want 0 (cleared regardless of the archive outcome)",
			after.AttemptsFor(lcBeadID))
	}
}

// TestLifecycleReleaseDeadWorkerHandbackPathDoesNotClearAttempts pins the
// `if blocking {` guard on clearAttemptsAfterBlock (deadworkers.go) — the
// exact mirror of the `blocking &&` guard one line below it, which its
// sibling test (immediately after this one) pins.
//
// TestLifecycleReleaseDeadWorkerBlockingPathClearsAttemptsAfterTheTally
// proves only the POSITIVE half: the blocking path clears, and clears
// after the tally. Widening the guard to `if true` leaves that test green
// and makes the HANDBACK path clear too, which quietly disables the
// circuit breaker for good: AttemptsFor resets to 0 on every ordinary
// death, so `attempt` is forever 1, `attempt >= threshold` is never
// reached, and a hopeless bead is re-claimed, re-killed and re-handed-back
// forever — the very loop blockBead's own doc comment says it exists to
// stop.
//
// ABSENCE IS ASSERTED AGAINST A JOURNAL PROVEN NON-EMPTY. journal.Read
// reports a MISSING file as (nil, nil) (its own doc comment — see
// lifecycleRunDirExists), so "no BeadAttemptsCleared in the records" is
// vacuously true of a journal that was never read. The BeadAttemptFailed
// t.Fatalf below is that proof, and AttemptsFor == 1 is the same fact
// asserted as a produced VALUE rather than as an absence.
func TestLifecycleReleaseDeadWorkerHandbackPathDoesNotClearAttempts(t *testing.T) {
	fakeBeads := beads.NewFake()
	s, _, st, snap := lifecycleDeadWorkerFixture(t, fakeBeads, nil, "boom")
	// No prior BeadAttemptFailed seeded: attempt = 1, below the default
	// threshold — the handback path, not the blocking one.
	if s.Config.Guardrails.DeadWorkerAttempts <= 1 {
		t.Fatalf("fixture is not set up: dead_worker_attempts = %d, want > 1 so attempt 1 is a "+
			"handback rather than a block", s.Config.Guardrails.DeadWorkerAttempts)
	}
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if board.AttemptsFor(lcBeadID) != 0 {
		t.Fatalf("fixture is not set up: AttemptsFor(%s) = %d, want 0", lcBeadID, board.AttemptsFor(lcBeadID))
	}
	run := board.Runs[lcRunID]
	report := &TickReport{}

	if err := s.releaseDeadWorker(run, board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("releaseDeadWorker: %v", err)
	}

	// Fixture honesty: the handback really ran, and the block really did
	// not — otherwise this is a test of the blocking path wearing the
	// wrong name.
	if len(fakeBeads.Released) != 1 || fakeBeads.Released[0] != lcBeadID {
		t.Fatalf("fakeBeads.Released = %v, want [%s] — this must be the handback path", fakeBeads.Released, lcBeadID)
	}
	if len(fakeBeads.Blocked) != 0 {
		t.Fatalf("fakeBeads.Blocked = %v, want none — this must be the handback path", fakeBeads.Blocked)
	}

	records, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("read scheduler journal: %v", err)
	}
	seen := map[string]int{}
	for _, r := range records {
		seen[r.Event]++
	}
	if seen[events.BeadAttemptFailed] != 1 {
		t.Fatalf("scheduler journal = %+v, want exactly one BeadAttemptFailed (this death's own "+
			"tally) — without it the absence check below is vacuous", records)
	}
	if n := seen[events.BeadAttemptsCleared]; n != 0 {
		t.Errorf("scheduler journal has %d BeadAttemptsCleared event(s) after an ORDINARY death "+
			"(%+v) — only a block may void the tally; clearing it here freezes attempt at 1 "+
			"forever and the circuit breaker can never fire", n, records)
	}
	for _, a := range report.Actions {
		if a.Kind == "attempts-cleared" {
			t.Errorf("report.Actions contains %+v, want no attempts-cleared action on the handback path", a)
		}
	}

	after, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("reload board: %v", err)
	}
	if got := after.AttemptsFor(lcBeadID); got != 1 {
		t.Errorf("AttemptsFor after one ordinary death = %d, want 1 — a tally reset to 0 on every "+
			"handback is what makes `attempt >= threshold` unreachable", got)
	}
}

// TestLifecycleReleaseDeadWorkerHandbackPathDoesNotRetractOnArchiveFailure
// pins the `blocking &&` half of releaseDeadWorker's guard on
// retractTheArchiveClaim (deadworkers.go): a handback-path death (attempt
// below threshold) never wrote a block note promising an archive path in
// the first place, so an archive failure on THAT path must correct
// nothing. Widening the guard to fire unconditionally would still be
// "correct" in the sense that correctTheBlockNote degrades gracefully —
// but it would call Beads.Note with a claim about a note that was never
// written, which is exactly what this test refuses.
func TestLifecycleReleaseDeadWorkerHandbackPathDoesNotRetractOnArchiveFailure(t *testing.T) {
	fakeBeads := beads.NewFake()
	s, cfg, st, snap := lifecycleDeadWorkerFixture(t, fakeBeads, nil, "boom")
	// No prior BeadAttemptFailed seeded: attempt = 1, below the default
	// threshold of 3 — the handback path, not the blocking one.
	if err := os.WriteFile(cfg.ArchiveDir(), []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("seed archive_dir as a file: %v", err)
	}
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	run := board.Runs[lcRunID]
	report := &TickReport{}

	if err := s.releaseDeadWorker(run, board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("releaseDeadWorker: %v", err)
	}

	archiveErr := false
	for _, e := range report.Errors {
		if strings.Contains(e, "could not archive the dead run's journal") {
			archiveErr = true
		}
	}
	if !archiveErr {
		t.Errorf("report.Errors = %v, want an archive-failure line", report.Errors)
	}
	if len(fakeBeads.Notes[lcBeadID]) != 0 {
		t.Errorf("fakeBeads.Notes[%s] = %v, want none — the handback path never promised an archive path to retract",
			lcBeadID, fakeBeads.Notes[lcBeadID])
	}
}

// TestLifecycleReleaseDeadWorkerThreadsOneWhenThroughThePlanAndTheMove
// proves the contract cited in releaseDeadWorker's own doc comment: the path named in the block note (planned, computed
// once, early) and the path the run is actually archived TO must be the
// SAME instant, not two independent clock readings.
//
// A STATIC test clock cannot catch a second reading — if the clock never
// advances, a stale `when` and a fresh one are numerically identical.
// This test uses a COUNTING clock instead: every s.Clock() call after
// the fixture returns advances by an hour, so archiveRun taking its own
// fresh reading (rather than using the `when` it was handed) would name
// a directory an hour later than the block note's own "Archived
// journals:" line predicts — deleting the `if when != nil` override in
// archiveRun (release.go), or handing archiveDeadRun a second, advanced
// reading, both produce that mismatch.
func TestLifecycleReleaseDeadWorkerThreadsOneWhenThroughThePlanAndTheMove(t *testing.T) {
	fakeBeads := beads.NewFake()
	s, _, st, clk := newLifecycleScheduler(t, fakeBeads)
	lifecycleSpawnRun(t, st, lcRunID, lcBeadID, lcPaneID)
	snap := lifecycleAttachPane(t, s, lcPaneID, "worker")
	if _, err := st.Record(lcRunID, events.WorkerFailed,
		map[string]any{"error": "boom"}, events.ActorWorker); err != nil {
		t.Fatalf("seed worker failure: %v", err)
	}
	clk.now = clk.now.Add(200 * time.Second) // past the 120s default grace
	// Two prior deaths — this one reaches the default threshold (3), so
	// the blocking path runs and writes the block note this test reads.
	for i := 0; i < 2; i++ {
		if _, err := st.Record(config.SchedulerRunID, events.BeadAttemptFailed,
			map[string]any{"bead": lcBeadID, "reason": "earlier death"}, events.ActorScheduler); err != nil {
			t.Fatalf("seed prior attempt %d: %v", i, err)
		}
	}
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	run := board.Runs[lcRunID]

	// From here, EVERY s.Clock() read advances by an hour — see the test's
	// own doc comment for why this, not a static clock, is what exposes a
	// second reading.
	tick := clk.now
	s.Clock = func() time.Time {
		tick = tick.Add(time.Hour)
		return tick
	}
	report := &TickReport{}

	if err := s.releaseDeadWorker(run, board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("releaseDeadWorker: %v", err)
	}

	var archivedPath string
	for _, a := range report.Actions {
		if a.Kind == "archived" {
			archivedPath = a.Detail
		}
	}
	if archivedPath == "" {
		t.Fatalf("report.Actions = %+v, want an archived action", report.Actions)
	}
	// blockBead's note reaches `bd block` as a reason (Fake.BlockedReasons),
	// not through Note() (Fake.Notes) — see beads.Fake's own doc comment
	// on Notes: "Only DIRECT calls".
	blockNote, ok := fakeBeads.BlockedReasons[lcBeadID]
	if !ok || blockNote == "" {
		t.Fatalf("fakeBeads.BlockedReasons[%s] is empty, want the block note", lcBeadID)
	}
	if !strings.Contains(blockNote, archivedPath) {
		t.Errorf("block note = %q, does not name the archived path %q — the block note's "+
			"planned path and the actual move used different `when`s", blockNote, archivedPath)
	}
}

// -- closeRunPane: the protect guard --------------------------------------

func TestLifecycleCloseRunPaneNeverSignalsTheProtectedHomePane(t *testing.T) {
	s, _, _, _ := newLifecycleScheduler(t, beads.NewFake())
	homePane := "terminal_home"
	snap := lifecycleAttachPane(t, s, homePane, "scheduler")
	var killed []int
	s.OpenProcess = terminate.KillOpener(func(pid int, _ syscall.Signal) error {
		killed = append(killed, pid)
		return nil
	})
	pid := int64(4242)
	run := model.RunState{RunID: lcRunID, PaneID: &homePane, WorkerPID: &pid}
	report := &TickReport{}

	s.closeRunPane(run, snap, lcWorkerTabs(), &homePane, report)

	if len(killed) != 0 {
		t.Errorf("Kill was called with %v, want no calls — the home pane must never be signalled", killed)
	}
	if len(report.Actions) != 0 {
		t.Errorf("report.Actions = %+v, want none — a protected pane is not acted on at all", report.Actions)
	}
	if lifecyclePaneGone(t, s, homePane) {
		t.Error("the home pane was closed; it must be protected")
	}
}

// TestLifecycleCloseRunPaneReportsAClosePaneFailure pins the error arm of
// closeRunPane (release.go) — the one release.go's own doc comment singles
// out as this tick's decision over terminate's policy: "a ClosePane that
// errors is an entry in report.Errors rather than a line on stderr".
//
// Nothing else in this file can reach that arm: terminate.ReleasePane
// returns an error ONLY when it fell back to ClosePane and ClosePane
// failed, and the shared zellij.Fake has no way to fail a close (it can
// fail a dump and a rename, and nothing else) — hence lifecycleZellij.
//
// Deleting the report.Errors line leaves closeRunPane returning silently
// on a pane that is still on screen: the tick says nothing at all while a
// slot stays held. There is no action on this path either, so an
// Actions-based check cannot tell the two apart — only the error line can.
func TestLifecycleCloseRunPaneReportsAClosePaneFailure(t *testing.T) {
	s, _, _, _ := newLifecycleScheduler(t, beads.NewFake())
	paneID := lcPaneID
	// Attach through the bare Fake first — lifecycleAttachPane asserts on
	// the concrete type — then wrap it for the call under test.
	snap := lifecycleAttachPane(t, s, paneID, "worker")
	zj := &lifecycleZellij{Fake: fakeOf(t, s), ClosePaneErr: errors.New("zellij is not answering")}
	s.Mux = adaptFake(zj)
	// No WorkerPID: terminate.Wrapper refuses outright ("no wrapper pid on
	// record"), which is what routes this through the ClosePane fallback.
	run := model.RunState{RunID: lcRunID, PaneID: &paneID}
	report := &TickReport{}

	s.closeRunPane(run, snap, lcWorkerTabs(), nil, report)

	// Fixture honesty: the fallback really was taken, so the assertions
	// below are about a branch that was actually entered.
	if len(zj.CloseCalls) != 1 || zj.CloseCalls[0] != paneID {
		t.Fatalf("ClosePane calls = %v, want exactly one for %s — the error arm was never reached",
			zj.CloseCalls, paneID)
	}
	want := fmt.Sprintf("%s: could not close pane %s: zellij is not answering", lcRunID, paneID)
	if len(report.Errors) != 1 || report.Errors[0] != want {
		t.Errorf("report.Errors = %q, want [%q] — a failed pane close must not be silent", report.Errors, want)
	}
	if len(report.Actions) != 0 {
		t.Errorf("report.Actions = %+v, want none — nothing was released", report.Actions)
	}
	if lifecyclePaneGone(t, s, paneID) {
		t.Error("the pane is gone from the session; this fixture must leave it stuck on screen")
	}
}

// TestLifecycleCloseRunPaneRestoresFocusToTheHomePaneOnTheFallback pins
// the HomePaneID callback release.go hands terminate.ReleasePane —
// which zellij.CLI.ClosePane documents as load-bearing.
//
// Collapsing that callback to a bare `return ""` keeps the WHOLE package
// green. Every other fallback-path row in this file passes
// homePaneID = nil, so the non-nil branch is never entered; the one row
// that does pass a non-nil home pane
// (TestLifecycleCloseRunPaneNeverSignalsTheProtectedHomePane) exercises
// Protect and returns at that gate, before the fallback exists.
//
// Nothing about the report can see the difference: the pane is closed
// either way and the "closed pane … directly" line is identical. What
// changes is where the OPERATOR'S CURSOR ends up — zellij has to focus a
// pane to close it, so with no restore the supervisor is left parked in
// the slaves tab after every fallback close. Hence an assertion on the
// SEQUENCE of focus moves rather than on an action or an error.
func TestLifecycleCloseRunPaneRestoresFocusToTheHomePaneOnTheFallback(t *testing.T) {
	s, _, _, _ := newLifecycleScheduler(t, beads.NewFake())
	homePane := "terminal_home"
	paneID := lcPaneID
	_ = lifecycleAttachPane(t, s, homePane, "scheduler")
	snap := lifecycleAttachPane(t, s, paneID, "worker")
	fake := fakeOf(t, s)
	// Only the focus moves the release itself makes are of interest.
	// Seeding above makes none today; clearing keeps that a property of
	// this test rather than of the helpers.
	fake.FocusCalls = nil
	// No WorkerPID: terminate.Wrapper refuses outright ("no wrapper pid
	// on record"), and the ClosePane fallback is the ONLY path on which
	// HomePaneID is consulted at all (terminate.ReleasePane's contract).
	run := model.RunState{RunID: lcRunID, PaneID: &paneID}
	report := &TickReport{}

	s.closeRunPane(run, snap, lcWorkerTabs(), &homePane, report)

	// Fixture honesty: the fallback really was taken, and the victim was
	// the worker pane — otherwise an empty FocusCalls would fail the
	// assertion below for a reason that has nothing to do with restoring
	// focus.
	if len(fake.Closed) != 1 || fake.Closed[0] != paneID {
		t.Fatalf("ClosePane calls = %v, want exactly one for %s — the fallback was never reached, "+
			"so the focus assertions below would be about a branch nothing entered", fake.Closed, paneID)
	}
	if len(fake.FocusCalls) == 0 {
		t.Fatalf("FocusCalls is empty — zellij must focus a pane to close it, so the close itself " +
			"was not modelled and this fixture cannot say anything about the restore")
	}
	if last := fake.FocusCalls[len(fake.FocusCalls)-1]; last != homePane {
		t.Errorf("FocusCalls = %v, want %q LAST — closing a pane focuses it, so without the "+
			"home-pane restore the operator's cursor is left parked in the slaves tab after "+
			"every fallback close", fake.FocusCalls, homePane)
	}
}

// -- dropWorktree -----------------------------------------------------

func TestLifecycleDropWorktreeIsANoOpWhenConfiguredOff(t *testing.T) {
	s, cfg, _, _ := newLifecycleScheduler(t, beads.NewFake())
	cfg.Worktree.RemoveOnArchive = false
	s.Config = cfg
	dir := t.TempDir()
	run := model.RunState{RunID: lcRunID, Worktree: dir}
	report := &TickReport{}

	s.dropWorktree(model.Board{}, run, report)

	if len(report.Actions) != 0 || len(report.Errors) != 0 {
		t.Errorf("report = %+v/%+v, want a no-op with remove_on_archive off", report.Actions, report.Errors)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("the worktree directory was touched: %v", err)
	}
}

func TestLifecycleDropWorktreeIsANoOpWithNoWorktree(t *testing.T) {
	s, cfg, _, _ := newLifecycleScheduler(t, beads.NewFake())
	cfg.Worktree.RemoveOnArchive = true
	s.Config = cfg
	run := model.RunState{RunID: lcRunID}
	report := &TickReport{}

	s.dropWorktree(model.Board{}, run, report)

	if len(report.Actions) != 0 || len(report.Errors) != 0 {
		t.Errorf("report = %+v/%+v, want a no-op for a run with no worktree", report.Actions, report.Errors)
	}
}

func TestLifecycleDropWorktreeKeepsATreeGitRefusesAsDirty(t *testing.T) {
	s, cfg, _, _ := newLifecycleScheduler(t, beads.NewFake())
	cfg.Worktree.RemoveOnArchive = true
	s.Config = cfg
	rec := &process.RecordingRunner{}
	rec.Register([]string{"git", "-C", cfg.RepoRoot, "worktree", "remove"},
		"fatal: '/wt' contains modified or untracked files, use --force to delete it", 128)
	s.Runner = rec
	// Still exists on disk, so the refusal leaves it in place.
	dir := t.TempDir()
	run := model.RunState{RunID: lcRunID, Worktree: dir}
	report := &TickReport{}

	s.dropWorktree(model.Board{}, run, report)

	if len(report.Actions) != 1 || report.Actions[0].Kind != worktreeKeptKind ||
		!strings.Contains(report.Actions[0].Detail, dir+" kept: uncommitted changes (") {
		t.Errorf("report.Actions = %+v, want one worktree-kept naming %q and its uncommitted changes", report.Actions, dir)
	}
	if !strings.HasSuffix(report.Actions[0].Detail,
		"); left for the worktree sweep, which saves them before removing the tree") {
		t.Errorf("Detail = %q, want the full worktree-sweep tail", report.Actions[0].Detail)
	}
	if len(report.Errors) != 0 {
		t.Errorf("report.Errors = %v, want none for a dirty tree", report.Errors)
	}
	for _, call := range rec.Calls {
		if strings.Contains(strings.Join(call, " "), "--force") {
			t.Errorf("a forced git call was run: %v", call)
		}
	}
}

func TestLifecycleDropWorktreeReportsAFailureToRemove(t *testing.T) {
	s, cfg, _, _ := newLifecycleScheduler(t, beads.NewFake())
	cfg.Worktree.RemoveOnArchive = true
	s.Config = cfg
	s.Runner = &process.RecordingRunner{Default: &process.CommandResult{ReturnCode: 1}}
	// Still exists on disk — the condition that makes a failed `git
	// worktree remove` a genuine failure rather than "already gone". Git's
	// output does not name a dirty tree, so this is not a worktree-kept.
	dir := t.TempDir()
	run := model.RunState{RunID: lcRunID, Worktree: dir}
	report := &TickReport{}

	s.dropWorktree(model.Board{}, run, report)

	if len(report.Actions) != 0 {
		t.Errorf("report.Actions = %+v, want none", report.Actions)
	}
	if len(report.Errors) != 1 || !strings.Contains(report.Errors[0], dir) {
		t.Errorf("report.Errors = %v, want one line naming %q", report.Errors, dir)
	}
}

// -- reap -----------------------------------------------------------------

func TestLifecycleReapHoldsWhenThePullRequestIsNotMerged(t *testing.T) {
	s, cfg, st, _ := newLifecycleScheduler(t, beads.NewFake())
	cfg.Reap.RequirePRMerged = true
	cfg.Worktree.RemoveOnArchive = true
	s.Config = cfg
	// A bare RecordingRunner (falls back to a 0-exit default for any
	// unmatched call — see its own doc comment) so that IF dropWorktree
	// were reached, it would cleanly report a removal rather than
	// shelling out to a real git against a directory that is not
	// actually a worktree.
	s.Runner = &process.RecordingRunner{}
	lifecycleSpawnRun(t, st, lcRunID, lcBeadID, lcPaneID)
	// A real pane, not just a journalled pane_id: the hold must stop
	// BEFORE closeRunPane, and a test with no pane in the session cannot
	// tell "the hold ran first" from "the hold ran after closeRunPane,
	// which found nothing to close" — moving the guard below
	// closeRunPane would pass silently against an empty snapshot.
	_ = lifecycleAttachPane(t, s, lcPaneID, "worker")
	// Same reasoning for the worktree: with none seeded, hoisting
	// dropWorktree above the guard has nothing to remove and passes
	// silently too, while actually destroying unmerged work.
	worktreeDir := t.TempDir()
	if _, err := st.Record(lcRunID, events.RunWorktreeReady,
		map[string]any{"path": worktreeDir, "branch": lcRunID}, events.ActorScheduler); err != nil {
		t.Fatalf("seed worktree: %v", err)
	}
	if _, err := st.Record(lcRunID, events.RunBeadClosed, nil, events.ActorScheduler); err != nil {
		t.Fatalf("seed bead-closed: %v", err)
	}
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if len(board.Reapable()) != 1 {
		t.Fatalf("fixture is not set up: Reapable() = %+v, want one run", board.Reapable())
	}
	snap, err := s.Mux.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	report := &TickReport{}

	if err := s.reap(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("reap: %v", err)
	}

	if len(report.Actions) != 0 {
		t.Errorf("report.Actions = %+v, want none — an unmerged PR must not be culled, its pane closed, or its worktree removed", report.Actions)
	}
	if len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "not culling") {
		t.Errorf("report.Errors = %v, want one require_pr_merged line", report.Errors)
	}
	if !lifecycleRunDirExists(t, cfg, lcRunID) {
		t.Error("the run's journal was archived despite the require_pr_merged hold")
	}
	if lifecyclePaneGone(t, s, lcPaneID) {
		t.Error("the run's pane was closed despite the require_pr_merged hold — the hold must stop before closeRunPane, not just before the archive")
	}
	if len(s.Runner.(*process.RecordingRunner).Calls) != 0 {
		t.Errorf("worktree removal was attempted (%v) despite the require_pr_merged hold — dropWorktree must not run either",
			s.Runner.(*process.RecordingRunner).Calls)
	}
}

// TestLifecycleReapCullsARunWhoseMergedPRSatisfiesTheGate is the
// TRUE-FLAG / MERGED-PR half of reap.go's require_pr_merged gate. Its
// sibling above is the true-flag / UNMERGED half, and those two are the
// only rows in this package that set the flag at all.
//
// Without this row the gate's second conjunct is DELETABLE:
//
//	if s.Config.Reap.RequirePRMerged && !run.Merged() {   // pristine
//	if s.Config.Reap.RequirePRMerged {                    // mutant
//
// leaves the whole package green while require_pr_merged degrades from
// "hold the unmerged ones" into "never reap anything" — every finished
// run holding its pane and its slot forever, with the tick reporting
// "not culling" on runs whose pull request actually landed. A slot leak
// with a green suite; the hold row above cannot see it, because its run
// is unmerged and is held under both readings.
func TestLifecycleReapCullsARunWhoseMergedPRSatisfiesTheGate(t *testing.T) {
	s, cfg, st, _ := newLifecycleScheduler(t, beads.NewFake())
	s.Config.Reap.RequirePRMerged = true
	lifecycleSpawnRun(t, st, lcRunID, lcBeadID, lcPaneID)
	// A real pane, so "the run was culled" is checked against the session
	// rather than against the report alone.
	_ = lifecycleAttachPane(t, s, lcPaneID, "worker")
	// "merged" MUST be lowercase: model folds this field through
	// enumField(data["state"], prStates, …) and prStates is
	// enumTable(PrOpen, PrMerged, PrClosed) with PrMerged = "merged", so
	// "MERGED" is not carried and silently takes the default — the run
	// would fold to an OPEN pull request and this test would pass by
	// taking the very hold path it exists to prove is not taken. The
	// Merged() guard below is what keeps that from ever being silent.
	if _, err := st.Record(lcRunID, events.RunPRState,
		map[string]any{"number": 7, "state": "merged"}, events.ActorScheduler); err != nil {
		t.Fatalf("seed pr state: %v", err)
	}
	if _, err := st.Record(lcRunID, events.RunBeadClosed, nil, events.ActorScheduler); err != nil {
		t.Fatalf("seed bead-closed: %v", err)
	}
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	reapable := board.Reapable()
	if len(reapable) != 1 {
		t.Fatalf("fixture is not set up: Reapable() = %+v, want one run", reapable)
	}
	// Fixture honesty, on a MEASURED fact rather than on the seed: the
	// merged branch of the gate is only reached if the run really did
	// fold to a merged pull request.
	if !reapable[0].Merged() {
		t.Fatalf("fixture is not set up: run.PR = %+v, Merged() = false — this row exists to "+
			"exercise the MERGED side of require_pr_merged, and an unmerged run would take the "+
			"hold path under both the pristine gate and the mutant, proving nothing", reapable[0].PR)
	}
	snap, err := s.Mux.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	report := &TickReport{}

	if err := s.reap(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("reap: %v", err)
	}

	if len(report.Errors) != 0 {
		t.Errorf("report.Errors = %q, want none — require_pr_merged is a gate on UNMERGED runs; "+
			"a merged one must not be reported as \"not culling\"", report.Errors)
	}
	var archived string
	for _, a := range report.Actions {
		if a.Kind == "archived" {
			archived = a.Detail
		}
	}
	if archived == "" {
		t.Errorf("report.Actions = %+v, want an archived action — a closed bead whose PR is "+
			"merged is reapable even with require_pr_merged on", report.Actions)
	}
	if lifecycleRunDirExists(t, cfg, lcRunID) {
		t.Error("the run's journal is still in runs/; a merged PR must be culled and archived")
	}
	if !lifecyclePaneGone(t, s, lcPaneID) {
		t.Error("the run's pane is still in the session; a merged PR must have its pane released, " +
			"not held forever behind require_pr_merged")
	}
}

// TestReapRequirePRMergedFollowsTheRunsResolvedGate pins reap.require_pr_merged
// per terminal gate: each row closes the bead of a run claimed under a gate,
// with the pull request the row names, and observes whether reap culled it.
func TestReapRequirePRMergedFollowsTheRunsResolvedGate(t *testing.T) {
	open := map[string]any{"number": 7, "state": "open", "ci": "success"}
	for _, tc := range []struct {
		name, gate string
		pr         map[string]any // nil: no pull request reported
		reaped     bool
	}{
		{"merged-pr holds an open PR", "merged-pr", open, false},
		{"merged-pr culls a merged PR", "merged-pr", map[string]any{"number": 7, "state": "merged"}, true},
		{"ready-pr holds a run with no PR", "ready-pr", nil, false},
		{"ready-pr holds a draft PR", "ready-pr", map[string]any{"number": 7, "state": "open", "is_draft": true}, false},
		{"ready-pr holds a failing PR", "ready-pr", map[string]any{"number": 7, "state": "open", "ci": "failure"}, false},
		{"ready-pr holds a closed PR", "ready-pr", map[string]any{"number": 7, "state": "closed"}, false},
		{"ready-pr culls an open ready PR", "ready-pr", open, true},
		{"ready-pr culls a merged PR", "ready-pr", map[string]any{"number": 7, "state": "merged"}, true},
		{"draft-pr holds a run with no PR", "draft-pr", nil, false},
		{"draft-pr culls a draft PR", "draft-pr", map[string]any{"number": 7, "state": "open", "is_draft": true}, true},
		{"commit culls a run with no PR", "commit", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, cfg, st, _ := newLifecycleScheduler(t, beads.NewFake())
			s.Config.Reap.RequirePRMerged = true
			if _, err := st.Record(lcRunID, events.RunClaimed, map[string]any{
				"bead": lcBeadID, "domain": "rust", events.RunClaimedTerminalGateKey: tc.gate,
			}, events.ActorScheduler); err != nil {
				t.Fatal(err)
			}
			if _, err := st.Record(lcRunID, events.RunSpawned, map[string]any{"pane_id": lcPaneID}, events.ActorScheduler); err != nil {
				t.Fatal(err)
			}
			_ = lifecycleAttachPane(t, s, lcPaneID, "worker")
			if tc.pr != nil {
				if _, err := st.Record(lcRunID, events.RunPRState, tc.pr, events.ActorScheduler); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := st.Record(lcRunID, events.RunBeadClosed, nil, events.ActorScheduler); err != nil {
				t.Fatal(err)
			}
			board, err := st.LoadBoard()
			if err != nil || len(board.Reapable()) != 1 || board.Reapable()[0].TerminalGate != tc.gate {
				t.Fatalf("fixture is not set up: %v, Reapable = %+v", err, board.Reapable())
			}
			snap, err := s.Mux.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			report := &TickReport{}

			if err := s.reap(board, snap, lcWorkerTabs(), nil, report); err != nil {
				t.Fatalf("reap: %v", err)
			}

			gone := !lifecycleRunDirExists(t, cfg, lcRunID)
			if gone != tc.reaped {
				t.Errorf("run archived = %v, want %v (errors %q)", gone, tc.reaped, report.Errors)
			}
			if tc.reaped && len(report.Errors) != 0 {
				t.Errorf("a culled run reported %q", report.Errors)
			}
			if !tc.reaped && (len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "not culling")) {
				t.Errorf("a held run reported %q, want one require_pr_merged line", report.Errors)
			}
		})
	}
}

// A run whose claim recorded no gate (an older journal, an adopted pane)
// takes its gate from the lifecycle declaration; one that does not resolve is
// reported and held to the merged-pr condition reap always enforced.
func TestReapRequirePRMergedResolvesTheGateForALegacyClaim(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lifecycle LifecycleResolver
		reaped    bool
		wantError string
	}{
		{"declared commit gate", lifecycleStub("commit", nil), true, ""},
		{"no lifecycle wired", nil, false, "not merged"},
		{"unresolvable lifecycle", lifecycleStub("", errors.New("broken declaration")), false, "broken declaration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, cfg, st, _ := newLifecycleScheduler(t, beads.NewFake())
			s.Config.Reap.RequirePRMerged = true
			s.Lifecycle = tc.lifecycle
			lifecycleSpawnRun(t, st, lcRunID, lcBeadID, lcPaneID)
			_ = lifecycleAttachPane(t, s, lcPaneID, "worker")
			if _, err := st.Record(lcRunID, events.RunBeadClosed, nil, events.ActorScheduler); err != nil {
				t.Fatal(err)
			}
			board, err := st.LoadBoard()
			if err != nil {
				t.Fatal(err)
			}
			snap, err := s.Mux.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			report := &TickReport{}

			if err := s.reap(board, snap, lcWorkerTabs(), nil, report); err != nil {
				t.Fatalf("reap: %v", err)
			}

			if gone := !lifecycleRunDirExists(t, cfg, lcRunID); gone != tc.reaped {
				t.Errorf("run archived = %v, want %v (errors %q)", gone, tc.reaped, report.Errors)
			}
			if joined := strings.Join(report.Errors, "\n"); !strings.Contains(joined, tc.wantError) {
				t.Errorf("errors = %q, want one containing %q", joined, tc.wantError)
			}
		})
	}
}

// TestLifecycleReapPropagatesAnArchiveFailure pins the asymmetry the spec
// calls out explicitly: unlike releaseDeadWorker, which FOLDS an
// archiveRun failure to UNARCHIVED (see
// TestLifecycleReleaseDeadWorkerFoldsAnArchiveFailureToUnarchived), reap
// lets the same failure PROPAGATE — the bead is already closed and the
// work is done, so there is no claim left to strand-protect. Same
// root-proof ENOTDIR fixture as that test, applied to reap instead, so
// both deliberately different policies over one failure are each pinned
// by a test that would catch the other one's behavior leaking in.
func TestLifecycleReapPropagatesAnArchiveFailure(t *testing.T) {
	s, cfg, st, _ := newLifecycleScheduler(t, beads.NewFake())
	lifecycleSpawnRun(t, st, lcRunID, lcBeadID, lcPaneID)
	_ = lifecycleAttachPane(t, s, lcPaneID, "worker")
	if _, err := st.Record(lcRunID, events.RunBeadClosed, nil, events.ActorScheduler); err != nil {
		t.Fatalf("seed bead-closed: %v", err)
	}
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if len(board.Reapable()) != 1 {
		t.Fatalf("fixture is not set up: Reapable() = %+v, want one run", board.Reapable())
	}
	snap, err := s.Mux.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	// Root-proof ENOTDIR: a FILE sits where the archive root should be a
	// directory — archive.Move's MkdirAll fails identically for uid 0 and
	// any other uid.
	if err := os.WriteFile(cfg.ArchiveDir(), []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("seed archive_dir as a file: %v", err)
	}
	report := &TickReport{}

	if err := s.reap(board, snap, lcWorkerTabs(), nil, report); err == nil {
		t.Fatal("reap returned a nil error, want the archive failure to propagate")
	}
	if !lifecycleRunDirExists(t, cfg, lcRunID) {
		t.Error("the run's journal is gone from runs/ despite the archive failing — it must stay put on a propagated error")
	}
}

// TestLifecycleReapRecordsTheReapedEventOnTheArchivedJournal pins the
// EVENT NAME reap writes (reap.go's events.RunReaped), which nothing else
// in this package checks.
//
// The mutant is events.RunReaped → events.RunReleased. It changes nothing
// observable anywhere else: model.fold treats both as a lifecycle
// terminator that nils PaneID, sessiontrace's bead_closed_to_reap stage (sessiontrace/envelope.go) accepts both, and
// the run directory is moved out of runs/ a moment later, so no board this
// suite reloads ever sees either. The whole consequence lands in the
// PERMANENT AUDIT TRAIL, inside the archive — which is therefore where
// this test reads.
//
// The journal is read back from where the run was actually archived TO
// (report's own `archived` detail), and the read is proven non-empty
// before anything is asserted absent: journal.Read reports a MISSING file
// as (nil, nil) (see lifecycleRunDirExists), so a wrong path would satisfy
// "no run.released here" for entirely the wrong reason.
func TestLifecycleReapRecordsTheReapedEventOnTheArchivedJournal(t *testing.T) {
	s, cfg, st, _ := newLifecycleScheduler(t, beads.NewFake())
	lifecycleSpawnRun(t, st, lcRunID, lcBeadID, lcPaneID)
	_ = lifecycleAttachPane(t, s, lcPaneID, "worker")
	if _, err := st.Record(lcRunID, events.RunBeadClosed, nil, events.ActorScheduler); err != nil {
		t.Fatalf("seed bead-closed: %v", err)
	}
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if len(board.Reapable()) != 1 {
		t.Fatalf("fixture is not set up: Reapable() = %+v, want one run", board.Reapable())
	}
	snap, err := s.Mux.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	report := &TickReport{}

	if err := s.reap(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("reap: %v", err)
	}

	var archivedPath string
	for _, a := range report.Actions {
		if a.Kind == "archived" {
			archivedPath = a.Detail
		}
	}
	if archivedPath == "" {
		t.Fatalf("report.Actions = %+v, want an archived action naming the destination", report.Actions)
	}
	if lifecycleRunDirExists(t, cfg, lcRunID) {
		t.Fatal("the run's journal is still in runs/; this test must read the ARCHIVED copy")
	}
	records, err := journal.Read(journal.Path(archivedPath))
	if err != nil {
		t.Fatalf("read the archived journal at %s: %v", archivedPath, err)
	}
	// Non-emptiness first: a missing file reads as (nil, nil), which would
	// satisfy every "not present" check below vacuously.
	if len(records) == 0 {
		t.Fatalf("archived journal at %s is empty — journal.Read reports a MISSING file as "+
			"(nil, nil), so the checks below would pass on a path that holds nothing", archivedPath)
	}
	var reaped *events.Event
	for i := range records {
		switch records[i].Event {
		case events.RunReaped:
			reaped = &records[i]
		case events.RunReleased:
			t.Errorf("archived journal record %d is %q — reap must record %q; the permanent audit "+
				"trail would otherwise say a finished run was RELEASED (phase 9's outcome) rather "+
				"than REAPED", i, events.RunReleased, events.RunReaped)
		}
	}
	if reaped == nil {
		t.Fatalf("archived journal = %+v, want a %q event", records, events.RunReaped)
	}
	if reaped.Data["reason"] != "bead closed by its pane" {
		t.Errorf("%s reason = %v, want %q", events.RunReaped, reaped.Data["reason"], "bead closed by its pane")
	}
	if reaped.Actor != events.ActorScheduler {
		t.Errorf("%s actor = %q, want %q", events.RunReaped, reaped.Actor, events.ActorScheduler)
	}
}

func TestLifecycleReapClosesTheRunEndToEnd(t *testing.T) {
	tel := telemetrytest.Install(t) // before the scheduler: Telemetry defaults to Current
	s, cfg, st, clk := newLifecycleScheduler(t, beads.NewFake())
	rec := &process.RecordingRunner{}
	rec.Register([]string{"git", "-C", cfg.RepoRoot, "worktree", "remove"}, "", 0)
	s.Runner = rec
	lifecycleSpawnRun(t, st, lcRunID, lcBeadID, lcPaneID)
	worktreeDir := t.TempDir()
	if _, err := st.Record(lcRunID, events.RunWorktreeReady,
		map[string]any{"path": worktreeDir, "branch": lcRunID}, events.ActorScheduler); err != nil {
		t.Fatalf("seed worktree: %v", err)
	}
	_ = lifecycleAttachPane(t, s, lcPaneID, "worker")
	if _, err := st.Record(lcRunID, events.RunBeadClosed, nil, events.ActorScheduler); err != nil {
		t.Fatalf("seed bead-closed: %v", err)
	}
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	snap, err := s.Mux.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	clk.now = clk.now.Add(200 * time.Second)
	report := &TickReport{Domain: "rust"}

	if err := s.reap(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("reap: %v", err)
	}

	kinds := map[string]bool{}
	for _, a := range report.Actions {
		kinds[a.Kind] = true
	}
	for _, want := range []string{"pane-released", "worktree-removed", "archived"} {
		if !kinds[want] {
			t.Errorf("report.Actions = %+v, missing a %q action", report.Actions, want)
		}
	}
	// A swap here does NOT error (journal.Read treats a missing file as
	// "no records, nil error" — see lifecycleRunDirExists's own comment),
	// so this line can never fire either way; kept because a REAL journal
	// tear (a different bug) would still land it. The span checks below,
	// not this absence check, are what actually catch the swap.
	for _, e := range report.Errors {
		if strings.Contains(e, "could not read the journal to measure it") {
			t.Errorf("report.Errors contains %q — finishSession must run BEFORE the archive", e)
		}
	}
	if lifecycleRunDirExists(t, cfg, lcRunID) {
		t.Error("the run's journal is still in runs/; reap must archive it")
	}
	if !lifecyclePaneGone(t, s, lcPaneID) {
		t.Error("the run's pane is still in the session")
	}
	lifecycleAssertRunSpan(t, tel, "reaped")
	// archiveRun's WriteSummary call actually lands a file, not just a
	// call: read the summary back from where the run was archived TO.
	var archivedPath string
	for _, a := range report.Actions {
		if a.Kind == "archived" {
			archivedPath = a.Detail
		}
	}
	if archivedPath == "" {
		t.Fatalf("report.Actions = %+v, want an archived action naming the destination", report.Actions)
	}
	summaryPath := filepath.Join(archivedPath, archive.SummaryFilename)
	summaryBody, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatalf("read %s: %v — archiveRun's WriteSummary call must have written it before the move", summaryPath, err)
	}
	if !strings.Contains(string(summaryBody), lcRunID) {
		t.Errorf("summary.json = %s, want it to name %q", summaryBody, lcRunID)
	}
}

func TestLifecycleForeignRunSummaryNamesTheReleaseCommand(t *testing.T) {
	if config.Program != "shachar" {
		t.Fatalf("config.Program = %q, want %q", config.Program, "shachar")
	}
	got := foreignRunSummary(model.RunState{RunID: lcRunID})["recovery"]
	if want := "shachar release --run " + lcRunID; got != want {
		t.Errorf("foreignRunSummary recovery = %v, want %q", got, want)
	}
}

// lcWorkerTabs is this fleet's worker tab set as lifecycleAttachPane lays it out.
func lcWorkerTabs() []multiplexer.TabInfo { return tabSet(muxTab(lcWorkerTabID)) }

// lcOffWorkflowRun seeds lcRunID as a Build run whose pull request is merged
// and whose bead is closed, blocked off-workflow by the scheduler; unblocked
// says whether a person has since cleared the block. It returns the board.
func lcOffWorkflowRun(t *testing.T, s *Scheduler, st *store.Store, unblocked bool) model.Board {
	t.Helper()
	lifecycleSpawnRun(t, st, lcRunID, lcBeadID, lcPaneID)
	_ = lifecycleAttachPane(t, s, lcPaneID, "worker")
	seed := []struct {
		event string
		data  map[string]any
		actor string
	}{
		{events.RunPRState, map[string]any{"number": 7, "state": "merged"}, events.ActorScheduler},
		{events.RunBlocked, map[string]any{"reason": "off-workflow: test", events.RunBlockedOffWorkflowKey: true}, events.ActorScheduler},
		{events.RunBeadClosed, map[string]any{"reported_by_pane": false}, events.ActorScheduler},
	}
	if unblocked {
		seed = append(seed, struct {
			event string
			data  map[string]any
			actor string
		}{events.RunUnblocked, map[string]any{}, events.ActorHuman})
	}
	for _, e := range seed {
		if _, err := st.Record(lcRunID, e.event, e.data, e.actor); err != nil {
			t.Fatalf("seed %s: %v", e.event, err)
		}
	}
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	reapable := board.Reapable()
	if len(reapable) != 1 || !reapable[0].OffWorkflowParked || reapable[0].Blocked == unblocked || !reapable[0].Merged() {
		t.Fatalf("fixture: Reapable() = %+v, want one merged, off-workflow-parked run with Blocked=%v", reapable, !unblocked)
	}
	return board
}

// lcCount is how many records of kind runID's journal (live or archived) holds.
func lcCount(t *testing.T, cfg config.Config, st *store.Store, runID, kind string) int {
	t.Helper()
	paths := []string{st.JournalPath(runID)}
	if entries, err := os.ReadDir(cfg.ArchiveDir()); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), runID+"-") {
				paths = append(paths, filepath.Join(cfg.ArchiveDir(), e.Name(), "journal.jsonl"))
			}
		}
	}
	n := 0
	for _, p := range paths {
		records, err := journal.Read(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		n += countEvents(records, kind)
	}
	return n
}

// TestLifecycleReapHoldsAnOffWorkflowParkedRun is reap's half of "Off-workflow
// parked run is not accepted as done" (at-5): a reapable run that is Blocked
// && OffWorkflowParked is skipped with a report line — no run.reaped, no
// run.summary, no archive, its pane left to park.
func TestLifecycleReapHoldsAnOffWorkflowParkedRun(t *testing.T) {
	s, cfg, st, _ := newLifecycleScheduler(t, beads.NewFake())
	board := lcOffWorkflowRun(t, s, st, false)
	snap, err := s.Mux.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	report := &TickReport{}

	if err := s.reap(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("reap: %v", err)
	}

	if !lifecycleRunDirExists(t, cfg, lcRunID) {
		t.Error("the held run was archived")
	}
	for _, kind := range []string{events.RunReaped, events.RunSummary} {
		if n := lcCount(t, cfg, st, lcRunID, kind); n != 0 {
			t.Errorf("%s records = %d, want none while the off-workflow block stands", kind, n)
		}
	}
	if a, ok := actionOf(*report, "reap-held"); !ok || a.RunID != lcRunID || !strings.Contains(a.Detail, "off-workflow") {
		t.Errorf("reap-held action = %+v (found %v), want one naming the off-workflow block: %v", a, ok, report.Actions)
	}
}

// TestLifecycleReapSummarisesAnUnblockedOffWorkflowRunBeforeReaping is at-6:
// once a person clears the off-workflow block, reap journals the run.summary
// that recordBeadClosed held back, then run.reaped, and archives the run.
func TestLifecycleReapSummarisesAnUnblockedOffWorkflowRunBeforeReaping(t *testing.T) {
	s, cfg, st, _ := newLifecycleScheduler(t, beads.NewFake())
	board := lcOffWorkflowRun(t, s, st, true)
	if n := lcCount(t, cfg, st, lcRunID, events.RunSummary); n != 0 {
		t.Fatalf("fixture: run.summary = %d before reap, want none", n)
	}
	snap, err := s.Mux.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	report := &TickReport{}

	if err := s.reap(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("reap: %v", err)
	}

	if lifecycleRunDirExists(t, cfg, lcRunID) {
		t.Fatalf("not archived: actions=%v errors=%v", report.Actions, report.Errors)
	}
	if s, r := lcCount(t, cfg, st, lcRunID, events.RunSummary), lcCount(t, cfg, st, lcRunID, events.RunReaped); s != 1 || r != 1 {
		t.Errorf("run.summary = %d, run.reaped = %d, want one each", s, r)
	}
}

// TestLifecycleMarkBeadClosedHoldsTheSummaryOfAnOffWorkflowParkedRun is
// recordBeadClosed's half of at-5: run.bead_closed is still recorded for a
// Blocked && OffWorkflowParked run, but run.summary is not; an ordinary
// Build run (the control) gets its summary as before.
func TestLifecycleMarkBeadClosedHoldsTheSummaryOfAnOffWorkflowParkedRun(t *testing.T) {
	for _, offWorkflow := range []bool{true, false} {
		t.Run(fmt.Sprintf("off_workflow=%v", offWorkflow), func(t *testing.T) {
			s, cfg, st, _ := newLifecycleScheduler(t, beads.NewFake())
			lifecycleSpawnRun(t, st, lcRunID, lcBeadID, lcPaneID)
			if offWorkflow {
				if _, err := st.Record(lcRunID, events.RunBlocked, map[string]any{
					"reason": "off-workflow: test", events.RunBlockedOffWorkflowKey: true,
				}, events.ActorScheduler); err != nil {
					t.Fatalf("seed block: %v", err)
				}
			}
			board, err := st.LoadBoard()
			if err != nil {
				t.Fatalf("LoadBoard: %v", err)
			}
			run := board.Runs[lcRunID]
			if run.Blocked != offWorkflow || run.OffWorkflowParked != offWorkflow {
				t.Fatalf("fixture: Blocked=%v OffWorkflowParked=%v, want %v", run.Blocked, run.OffWorkflowParked, offWorkflow)
			}

			if err := s.markBeadClosed(run, board, "the pane closed its bead", &TickReport{}); err != nil {
				t.Fatalf("markBeadClosed: %v", err)
			}

			if n := lcCount(t, cfg, st, lcRunID, events.RunBeadClosed); n != 1 {
				t.Errorf("run.bead_closed = %d, want 1", n)
			}
			want := 1
			if offWorkflow {
				want = 0
			}
			if n := lcCount(t, cfg, st, lcRunID, events.RunSummary); n != want {
				t.Errorf("run.summary = %d, want %d", n, want)
			}
		})
	}
}
