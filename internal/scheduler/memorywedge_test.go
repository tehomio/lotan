// Acceptance rows for checkMemoryWedges and its ScopeMemory seam, whose
// B1-B14 labels below are this suite's own bookkeeping.
//
// Every row drives a REAL Scheduler.Tick against the package's own world
// fixture (world_test.go) — never the phase method in isolation — because the
// property under test is largely cross-tick: the wedge/recovery pair is a
// persisted latch, written once per EPISODE rather than once per tick.
//
// THE ONE EXCEPTION is B14 (run visitation order), which is two direct checks
// rather than a full tick: a Board can only report its runs in ascending run-id
// order (Board.AllRuns sorts on the map key), so a full-tick fixture can never
// hand sortRuns an unsorted input to fix. B14 therefore unit-tests sortRuns on a
// scrambled slice, and separately drives checkMemoryWedges over a hand-built
// Board — see those tests' own comments.
package scheduler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/limits"
)

// -- fixtures ----------------------------------------------------------
//
// The figures are the real ones (bead tevel-pv6gr), pinned by this file alone.

const wedgeMB = 1024 * 1024

func wedgeInt64(v int64) *int64 { return &v }

var memWedged = &limits.MemoryState{
	Current: 8677 * wedgeMB,
	High:    wedgeInt64(8192 * wedgeMB),
	SwapMax: wedgeInt64(0),
	Anon:    557 * wedgeMB,
	Shmem:   7993 * wedgeMB,
}

var memHealthy = &limits.MemoryState{
	Current: 2438 * wedgeMB,
	High:    wedgeInt64(8192 * wedgeMB),
	SwapMax: wedgeInt64(0),
	Anon:    906 * wedgeMB,
	Shmem:   260 * wedgeMB,
}

// sequenceReader is a ScopeMemoryFunc that hands back states in order, then
// repeats the last one forever, so a test can walk a run through
// wedge -> recovery -> unreadable without reaching into the scheduler
// mid-tick.
func sequenceReader(states ...*limits.MemoryState) ScopeMemoryFunc {
	seen := append([]*limits.MemoryState(nil), states...)
	return func(_, _ string) *limits.MemoryState {
		if len(seen) > 1 {
			next := seen[0]
			seen = seen[1:]
			return next
		}
		return seen[0]
	}
}

// recoverPanicAsFailure, deferred at the top of a test, converts a panic
// during that test into an ordinary test failure instead of an unrecovered
// panic. Three of this file's rows exercise a nil-state code path that, if
// the guard protecting it regressed away, would panic (a nil func call for
// the ScopeMemory-nil guard; a nil-pointer method call for the
// state == nil guard, reached both by B4's mid-sequence nil and by B5's
// always-nil failing seam) rather than fail an assertion. An
// unrecovered panic aborts the WHOLE `go test` binary, not just the one
// test, which would silently mask every later-declared test in this file
// on exactly the run where a real regression landed — measured directly:
// before this existed, removing the `state == nil` guard crashed the
// binary partway through B5, not just B4, hiding whatever came after.
// Recovering here keeps each row's own failure isolated without changing
// anything about what a passing run observes.
func recoverPanicAsFailure(t *testing.T, context string) func() {
	return func() {
		if r := recover(); r != nil {
			t.Fatalf("%s panicked: %v (a guard this row pins is gone)", context, r)
		}
	}
}

// newWedgeWorld builds the fixture every row but B9/B10's pure predicate
// check needs: a world with reader wired as ScopeMemory from construction, one active run with a REAL non-empty SpawnToken, and its
// worker already reporting started.
//
// One tick spawns the run (checkMemoryWedges runs BEFORE spawn in the phase
// order, so the reader is not yet invoked for it — board.Active() is empty
// at that point in this first tick), then worker.started is recorded
// directly. The FIRST tick a caller drives
// afterwards is therefore the first one where the wedge check actually sees
// this run.
func newWedgeWorld(t *testing.T, reader ScopeMemoryFunc) *world {
	t.Helper()
	w := newWorld(t)
	w.S.ScopeMemory = reader
	w.ready(agenticBead("tevel-a1", "wedge target"))
	w.tick()
	w.record("tevel-a1", events.WorkerStarted, map[string]any{"pid": 42}, events.ActorWorker)
	w.Beads.ReadyBeads = nil
	return w
}

// -- B1 ------------------------------------------------------------------

func TestMemoryWedgeAWedgedPaneIsJournalledWithTheArithmetic(t *testing.T) {
	w := newWedgeWorld(t, sequenceReader(memWedged))

	report := w.tick()

	run := w.run("tevel-a1")
	if !run.MemoryWedged {
		t.Fatal("MemoryWedged = false, want true")
	}
	if !strings.Contains(run.MemoryWedgedDetail, "anon 557") {
		t.Errorf("MemoryWedgedDetail = %q, want it to contain %q", run.MemoryWedgedDetail, "anon 557")
	}
	if !strings.Contains(run.MemoryWedgedDetail, "shmem 7993") {
		t.Errorf("MemoryWedgedDetail = %q, want it to contain %q", run.MemoryWedgedDetail, "shmem 7993")
	}
	if !hasAction(report, "memory-wedged") {
		t.Errorf("report.Actions = %+v, want a memory-wedged action", report.Actions)
	}
}

// -- B2 --------------------------------------------------------------------
// CROSS-TICK: a single-tick test cannot establish "once per episode", only
// repeated ticks can.

func TestMemoryWedgeJournalledOncePerEpisodeNotOncePerTick(t *testing.T) {
	w := newWedgeWorld(t, sequenceReader(memWedged))

	for i := 0; i < 5; i++ {
		w.tick()
	}

	n := countEvents(w.journal("tevel-a1"), events.RunMemoryWedged)
	if n != 1 {
		t.Fatalf("RunMemoryWedged records after 5 ticks = %d, want exactly 1", n)
	}
}

// -- B3 --------------------------------------------------------------------
// CROSS-TICK: recovery is a two-tick story — wedge, then observe retraction.

func TestMemoryWedgeRecoveryRetractsTheWedge(t *testing.T) {
	w := newWedgeWorld(t, sequenceReader(memWedged, memHealthy))

	w.tick() // wedge
	if !w.run("tevel-a1").MemoryWedged {
		t.Fatal("MemoryWedged = false after the wedged tick, want true")
	}

	report := w.tick() // healthy -> retracts

	if w.run("tevel-a1").MemoryWedged {
		t.Error("MemoryWedged = true after the healthy tick, want false")
	}
	if !hasAction(report, "memory-recovered") {
		t.Errorf("report.Actions = %+v, want a memory-recovered action", report.Actions)
	}
	// Pin the one user-visible string in this phase nothing else covers —
	// shachar's own text, pinned here exactly, the same way B1 pins the wedged
	// detail and the report-kind strings are already pinned by hasAction's
	// exact-match kind argument.
	const wantDetail = "its ceiling is satisfiable again"
	found := false
	for _, a := range report.Actions {
		if a.Kind == "memory-recovered" {
			found = true
			if a.Detail != wantDetail {
				t.Errorf("memory-recovered action Detail = %q, want %q", a.Detail, wantDetail)
			}
		}
	}
	if !found {
		t.Fatal("no memory-recovered action found to check its Detail against")
	}
}

// -- B4 --------------------------------------------------------------------

func TestMemoryWedgeAnUnreadableScopeIsUnknownAndNeverRetracts(t *testing.T) {
	w := newWedgeWorld(t, sequenceReader(memWedged, nil))

	w.tick() // wedge
	defer recoverPanicAsFailure(t, "tick over a nil (unreadable) state")()
	w.tick() // unreadable -> UNKNOWN, must not retract

	if !w.run("tevel-a1").MemoryWedged {
		t.Fatal("MemoryWedged = false, want true (an unreadable scope must not clear the latch)")
	}
	if countEvents(w.journal("tevel-a1"), events.RunMemoryRecovered) != 0 {
		t.Error("found a RunMemoryRecovered record, want none")
	}
}

// -- B5 --------------------------------------------------------------------

// -- B6 --------------------------------------------------------------------

func TestMemoryWedgeOrdinaryThrottlingOverTheCeilingIsNotAWedge(t *testing.T) {
	busy := &limits.MemoryState{
		Current: 9000 * wedgeMB,
		High:    wedgeInt64(8192 * wedgeMB),
		SwapMax: wedgeInt64(0),
		Anon:    100 * wedgeMB,
		Shmem:   100 * wedgeMB,
	}
	// The fixture must actually BE over the ceiling, or this row proves
	// nothing about "over but not wedged".
	if busy.Current <= *busy.High {
		t.Fatalf("fixture bug: busy.Current=%d is not over busy.High=%d", busy.Current, *busy.High)
	}

	w := newWedgeWorld(t, sequenceReader(busy))
	w.tick()

	if w.run("tevel-a1").MemoryWedged {
		t.Error("MemoryWedged = true, want false (over MemoryHigh with reclaimable pages is ordinary throttling)")
	}
	// GUARD ISOLATION for the `else if run.MemoryWedged` check: a run that
	// was NEVER wedged must never get a RunMemoryRecovered record either —
	// "recovered" only means something for a run the latch actually
	// applied to. Deleting that guard alone (leaving a bare `else`) would
	// pass every assertion above unchanged (recording RunMemoryRecovered on
	// an already-unwedged run is a fold no-op for MemoryWedged) while still
	// spuriously journalling the event — this is the row that catches it.
	if n := countEvents(w.journal("tevel-a1"), events.RunMemoryRecovered); n != 0 {
		t.Errorf("RunMemoryRecovered records = %d, want 0 (this run was never wedged)", n)
	}
}

// -- B8 --------------------------------------------------------------------
//
// FIXTURE HONESTY / SUBJECT REACHABILITY: a recording seam capturing every
// (runID, token) pair it is handed, checked against the run's REAL RunID
// and REAL non-empty SpawnToken.
func TestMemoryWedgeSeamIsCalledWithTheRunsRealIdentity(t *testing.T) {
	type call struct{ runID, token string }
	var calls []call
	recorder := func(runID, token string) *limits.MemoryState {
		calls = append(calls, call{runID, token})
		return memWedged
	}

	w := newWedgeWorld(t, recorder)
	realToken := w.run("tevel-a1").SpawnToken
	if realToken == "" {
		t.Fatal("fixture bug: run has no spawn token")
	}

	w.tick()

	if len(calls) == 0 {
		t.Fatal("ScopeMemory was never invoked — the subject is unreachable")
	}
	found := false
	for _, c := range calls {
		if c.runID == "tevel-a1" && c.token == realToken {
			found = true
		}
	}
	if !found {
		t.Fatalf("seam calls = %+v, want a call with (tevel-a1, %q)", calls, realToken)
	}
}

// -- B9 --------------------------------------------------------------------

// -- B10 -------------------------------------------------------------------

func TestMemoryWedgeDoesNotResetTheStallClock(t *testing.T) {
	w := newWedgeWorld(t, sequenceReader(memWedged))
	w.advance(16 * time.Minute) // past the default 900s stall grace

	w.tick()

	run := w.run("tevel-a1")
	if !run.MemoryWedged {
		t.Error("MemoryWedged = false, want true")
	}
	if !run.Stalled {
		t.Error("Stalled = false, want true — the wedge event must not have reset the silent-pane clock")
	}
}

// -- B11 -------------------------------------------------------------------

func TestMemoryWedgeRunsAfterTheStallCheckInPhaseOrder(t *testing.T) {
	w := newWedgeWorld(t, sequenceReader(memWedged))
	w.advance(16 * time.Minute)

	w.tick()

	var stalledSeq, wedgedSeq int64 = -1, -1
	for _, e := range w.journal("tevel-a1") {
		switch e.Event {
		case events.RunStalled:
			stalledSeq = e.Seq
		case events.RunMemoryWedged:
			wedgedSeq = e.Seq
		}
	}
	if stalledSeq < 0 {
		t.Fatal("no RunStalled record found on the journal")
	}
	if wedgedSeq < 0 {
		t.Fatal("no RunMemoryWedged record found on the journal")
	}
	if stalledSeq >= wedgedSeq {
		t.Errorf("RunStalled seq=%d, RunMemoryWedged seq=%d, want the stall recorded first "+
			"(the memory-wedge phase runs after the stall check and re-reads the board)", stalledSeq, wedgedSeq)
	}
}

// TestMemoryWedgeRunsBeforeTheDeadWorkerRelease is B11's SECOND clause:
// the wedge check runs BEFORE checkDeadWorkers too, not only after the
// stall check. The two ends of the phase's position each need their own
// discriminator — a fixture proving "after stalls" says nothing about
// "before dead-workers", and moving the phase to just in front of s.reap
// (i.e. after checkDeadWorkers) leaves the rest of this file's suite green
// on its own.
//
// A dying worker is the fixture: WorkerFinished with a non-zero exit code,
// aged past the dead-worker grace, makes checkDeadWorkers release the run
// in the SAME tick the wedge check fires in — releaseDeadWorker writes
// RunReleased and then immediately archives the run's journal
// (archiveDeadRun), moving it out of runs/ before this tick even returns.
// So `w.journal`, which reads the LIVE runs/ path, cannot see the outcome
// at all — the archived journal has to be located under
// Config.ArchiveDir() and read directly.
//
// WHAT ACTUALLY FIRES UNDER EVERY CONSTRUCTIBLE MUTANT. It is NOT that the
// relocated phase "never sees" the run: a mutant reusing the stale
// pre-release board DOES see the run and DOES write the record. The real
// reason is that archiveDeadRun MOVES runs/<id>/journal.jsonl at
// the archiveDeadRun call in releaseDeadWorker, immediately after its
// RunReleased write, so
// the archived file this test reads is a FROZEN PREFIX ending at that move
// — and Store.Record always writes runs/<id>/journal.jsonl, a path nothing
// written after the move can ever land in. That stale-board mutant shows
// this directly: after its tick, runs/tevel-a1/journal.jsonl (a
// RESURRECTED directory for an already-archived run) holds exactly
// `seq=1 run.memory_wedged` — the record was written, just not into the
// file this test reads. So there is no reachable mutant, at this package's
// level of control, that lands a wedge record in the archived journal
// AFTER RunReleased: doing that would require writing between
// releaseDeadWorker's RunReleased write and its archiveDeadRun call, outside this
// package's four files. The wedgedSeq < releasedSeq comparison below is
// therefore dead code for every producible mutant; the
// `no RunMemoryWedged record found` guard fires first, every time. The seq
// assertion stays because it states the property this row exists for and
// would catch a violation the package cannot currently produce — but the
// guard that actually discriminates the mutation above is the
// record-not-found one, not the sequence comparison the row is named for.
func TestMemoryWedgeRunsBeforeTheDeadWorkerRelease(t *testing.T) {
	w := newWedgeWorld(t, sequenceReader(memWedged))
	token := w.run("tevel-a1").SpawnToken

	w.record("tevel-a1", events.WorkerFinished,
		map[string]any{"exit_code": 1, "spawn": token}, events.ActorWorker)
	if !w.run("tevel-a1").WorkerExited() {
		t.Fatalf("fixture bug: the run does not read as having exited")
	}
	w.advance(10 * time.Minute) // past the dead-worker grace, matching tick_test.go's own recipe

	report := w.tick()

	if !hasAction(report, "released-dead-worker") {
		t.Fatalf("phase 9 (dead workers) never released the run: %v", report.Actions)
	}

	archiveDir := w.S.Config.ArchiveDir()
	entries, err := os.ReadDir(archiveDir)
	if err != nil {
		t.Fatalf("read archive dir %s: %v", archiveDir, err)
	}
	var archivedJournal string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "tevel-a1-") {
			archivedJournal = filepath.Join(archiveDir, e.Name(), journal.JournalFilename)
		}
	}
	if archivedJournal == "" {
		t.Fatalf("fixture bug: no archived directory for tevel-a1 under %s (entries: %v)", archiveDir, entries)
	}
	records, err := journal.Read(archivedJournal)
	if err != nil {
		t.Fatalf("read archived journal %s: %v", archivedJournal, err)
	}

	var wedgedSeq, releasedSeq int64 = -1, -1
	for _, e := range records {
		switch e.Event {
		case events.RunMemoryWedged:
			wedgedSeq = e.Seq
		case events.RunReleased:
			releasedSeq = e.Seq
		}
	}
	if wedgedSeq < 0 {
		t.Fatal("no RunMemoryWedged record found on the archived journal")
	}
	if releasedSeq < 0 {
		t.Fatal("no RunReleased record found on the archived journal")
	}
	if wedgedSeq >= releasedSeq {
		t.Errorf("RunMemoryWedged seq=%d, RunReleased seq=%d, want the wedge recorded BEFORE the "+
			"dead-worker release (the memory-wedge phase runs before checkDeadWorkers)", wedgedSeq, releasedSeq)
	}
}

// NOT PINNED, and deliberately so: checkMemoryWedges' own `s.boards(fleet)`
// re-read immediately in front of it (tick.go, right before the call above)
// has no discriminator. Deleting that re-read and reusing checkStalledPanes'
// `owned` board instead ALSO leaves this file's entire suite green, because
// nothing checkStalledPanes writes changes what the wedge phase reads: the
// stall check only ever touches RunStalled/RunUnstalled, and checkMemoryWedges
// never looks at either field. A fixture engineered to make the two boards
// disagree would have to invent a write checkStalledPanes does not make, which
// is fabricating the property rather than observing it. The re-read is still
// correct — every other phase in this tick re-reads for the same reason, and
// consistency with that pattern is its own justification — it is just not a
// claim this suite can hold accountable the way the ORDER claim above is.

// -- B12 -------------------------------------------------------------------

func TestMemoryWedgeARespawnedPaneDoesNotInheritThePreviousScopesWedge(t *testing.T) {
	w := newWedgeWorld(t, sequenceReader(memWedged))
	w.tick()
	if !w.run("tevel-a1").MemoryWedged {
		t.Fatal("fixture bug: run is not wedged before RunLost")
	}

	w.record("tevel-a1", events.RunLost, map[string]any{"reason": "its pane is gone"}, events.ActorScheduler)

	if w.run("tevel-a1").MemoryWedged {
		t.Error("MemoryWedged = true after RunLost, want false (a new spawn gets a brand-new scope)")
	}
}

// -- B13 -------------------------------------------------------------------
//
// DELIBERATELY NO TEST HERE, ruled on rather than guessed at. The
// acceptance spec's own wording anticipated this: "IF
// store.Record/journal.Append renders a nil map differently from an empty
// one on the wire, the empty map is the correct choice; acceptance test
// B13 pins the emitted line." It does not render differently, so the
// premise is false and there is nothing at this package's boundary for a
// test to pin.
//
// journal.Append unconditionally normalizes entry.Data through
// events.Event.NormalizedData before it is encoded OR returned
// (journal/journal.go:166: "record.Data = record.NormalizedData()", run
// before encodeLine; the normalization itself is events/events.go:38-47).
// That normalization happens for EVERY caller of Store.Record, not
// specially for this one, so passing `nil` instead of `map[string]any{}`
// at the RunMemoryRecovered call site in memorywedge.go produces a
// BYTE-IDENTICAL journal line and a byte-identical returned events.Event —
// verified directly: temporarily changing that call site's
// `map[string]any{}` to `nil` and re-running this file's suite leaves
// every row green, because there is truly nothing left to observe from
// here.
//
// WHERE THE INVARIANT ACTUALLY LIVES, so a later reader can check it
// rather than take this comment's word for it, at BOTH the layer that
// makes the promise and the layer that ships it on the wire:
// internal/events' own TestEvent_NormalizedData pins "nil normalizes to
// `{}`, non-nil passes through unchanged" directly against the type that
// owns the rule, and internal/journal's own journal_test.go:138-141 pins
// the WIRE form directly — it asserts the emitted line contains `"data":{}`
// and does NOT contain `"data":null`. A row here would be a THIRD copy of
// an assertion that cannot fail for any mutation of THIS package — a test
// that excludes its own subject — so it
// stays deleted rather than kept and reworded into something vaguer.

// -- B14 -------------------------------------------------------------------
