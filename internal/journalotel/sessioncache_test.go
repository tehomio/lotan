package journalotel_test

import (
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
)

func ev(seq int64, event string, data map[string]any) events.Event {
	return events.Event{Actor: "scheduler", Event: event, Run: "tevel-x1", Seq: seq,
		TS: "2026-01-02T03:04:05.123456Z", Data: data}
}

// Another process appends run.revived(B) (seq 3) while this one holds a warm cache for
// claimed(A). The next local append has seq 4 > lastSeq 2, so only the gap check
// (Seq != lastSeq+1) can notice the foreign opening and re-read.
func TestForeignOpeningAppendedBySeqGapMissesTheCache(t *testing.T) {
	rec := setup(t)
	path := jpath(t)
	a, b := telemetry.NewTraceID(), telemetry.NewTraceID()
	app(t, path, "scheduler", events.RunClaimed, map[string]any{"trace_id": a.String()})
	app(t, path, "worker", events.Note, nil)
	writeJournal(t, path,
		ev(1, events.RunClaimed, map[string]any{"trace_id": a.String()}),
		ev(2, events.Note, nil),
		ev(3, events.RunRevived, map[string]any{"trace_id": b.String()}))
	app(t, path, "worker", events.Note, nil)
	recs := rec.Logs.Records()
	if len(recs) != 3 {
		t.Fatalf("records = %d, want 3", len(recs))
	}
	wantSession(t, "warm claimed(A)", recs[0], a)
	wantSession(t, "warm note", recs[1], a)
	wantSession(t, "note after foreign revived(B)", recs[2], b)
}

// run.archived is correlated to the run's session, then its entry is evicted. The journal
// is swapped behind the bridge so the next append has seq 3 == the stale lastSeq(2)+1: a
// surviving entry would serve A; only eviction forces the re-read that finds B.
func TestRunArchivedIsCorrelatedThenEvictsTheEntry(t *testing.T) {
	rec := setup(t)
	path := jpath(t)
	a, b := telemetry.NewTraceID(), telemetry.NewTraceID()
	app(t, path, "scheduler", events.RunClaimed, map[string]any{"trace_id": a.String()})
	app(t, path, "scheduler", events.RunArchived, map[string]any{"path": "/x"})
	writeJournal(t, path,
		ev(1, events.RunClaimed, map[string]any{"trace_id": b.String()}),
		ev(2, events.Note, nil))
	app(t, path, "worker", events.Note, nil)
	recs := rec.Logs.Records()
	if len(recs) != 3 {
		t.Fatalf("records = %d, want 3", len(recs))
	}
	wantSession(t, "run.archived", recs[1], a)
	wantSession(t, "append after eviction", recs[2], b)
}
