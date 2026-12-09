package sessiontrace

import (
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
)

const (
	testTraceHex      = "0123456789abcdef0123456789abcdef"
	testFocusTraceHex = "fedcba9876543210fedcba9876543210"
)

// testJournal builds a run journal with one record per second from a fixed base.
type testJournal struct {
	t     testing.TB
	runID string
	base  time.Time
	next  int64
	recs  []events.Event
}

func newTestJournal(t testing.TB, runID string) *testJournal {
	t.Helper()
	return &testJournal{
		t: t, runID: runID, next: 1,
		base: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

func (j *testJournal) add(event string, data map[string]any) int64 {
	j.t.Helper()
	cp := make(map[string]any, len(data))
	for k, v := range data {
		cp[k] = v
	}
	actor := events.ActorScheduler
	if strings.HasPrefix(event, "worker.") || strings.HasPrefix(event, "input.") {
		actor = events.ActorWorker
	}
	seq := j.next
	j.next++
	j.recs = append(j.recs, events.Event{
		Run: j.runID, Seq: seq, Event: event, Actor: actor, Data: cp,
		TS: events.FormatTS(j.base.Add(time.Duration(seq) * time.Second)),
	})
	return seq
}

func (j *testJournal) claim(extra map[string]any) int64 {
	j.t.Helper()
	d := map[string]any{"bead": j.runID, "trace_id": testTraceHex}
	for k, v := range extra {
		d[k] = v
	}
	return j.add(events.RunClaimed, d)
}

func (j *testJournal) phase(phase, detail string) int64 {
	j.t.Helper()
	return j.add(events.WorkerPhase, map[string]any{"phase": phase, "detail": detail})
}

func (j *testJournal) records() []events.Event {
	return append([]events.Event(nil), j.recs...)
}

func (j *testJournal) at(seq int64) time.Time {
	j.t.Helper()
	for _, r := range j.recs {
		if r.Seq == seq {
			ts, ok := events.ParseTS(r.TS)
			if !ok {
				j.t.Fatalf("seq %d: unparseable ts %q", seq, r.TS)
			}
			return ts
		}
	}
	j.t.Fatalf("no record with seq %d", seq)
	return time.Time{}
}
