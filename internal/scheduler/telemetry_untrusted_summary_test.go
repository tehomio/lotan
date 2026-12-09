package scheduler

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
)

// TestClaimWithAPlantedFIFOSummaryStillClaims: a worker-planted FIFO as the
// newest archive's summary.json must neither block the tick (the claim reads
// it for the previous-session link) nor fail the claim — the run spawns and
// its run.claimed simply carries no prev_* keys. The tick is bounded so a
// regression fails here instead of hanging the suite.
func TestClaimWithAPlantedFIFOSummaryStillClaims(t *testing.T) {
	w := newWorld(t)
	// An older, valid summary: the planted newest one must not be skipped over to it.
	mintWriteArchive(t, w.S, "tevel-a1", map[string]any{summaryTraceIDKey: mintPrevTrace, summaryRootSpanIDKey: mintPrevSpan})
	dir, err := archive.Plan(w.S.Config.ArchiveDir(), "tevel-a1", time.Date(2999, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, archive.SummaryFilename), 0o644); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)

	type result struct {
		report TickReport
		err    error
	}
	done := make(chan result, 1)
	go func() {
		report, err := w.S.Tick(nil, nil)
		done <- result{report, err}
	}()
	var got result
	select {
	case got = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("tick did not return within 10s: blocked on the planted FIFO summary")
	}
	if got.err != nil {
		t.Fatalf("tick: %v", got.err)
	}
	if !hasAction(got.report, SpawnedKind) {
		t.Fatalf("actions = %v, errors = %v; want tevel-a1 spawned", got.report.Actions, got.report.Errors)
	}
	claimed := findEvent(w.journal("tevel-a1"), events.RunClaimed)
	if claimed == nil {
		t.Fatal("no run.claimed for tevel-a1")
	}
	if tid, _ := claimed.Data["trace_id"].(string); !mintHex32.MatchString(tid) {
		t.Errorf("trace_id = %v, want a fresh 32-hex id", claimed.Data["trace_id"])
	}
	mintAbsent(t, claimed.Data, "prev_trace_id", "prev_span_id")
}
