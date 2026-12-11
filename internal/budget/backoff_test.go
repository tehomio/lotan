package budget

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
)

func testBackoff(t *testing.T) *Backoff {
	t.Helper()
	b := NewBackoff(t.TempDir(), 30, 120)
	b.Jitter = func() float64 { return 0 }
	return b
}

func TestBackoffDoublesPerConsecutiveRateLimitUpToTheCeiling(t *testing.T) {
	b := testBackoff(t)
	var windows []time.Duration
	for i, key := range []string{"r/1", "r/2", "r/3", "r/4"} {
		out, err := b.Observe("anthropic", key, ExitRateLimited, noon.Add(time.Duration(i)*time.Minute))
		if err != nil || !out.RateLimited {
			t.Fatalf("observe %s: %+v, %v", key, out, err)
		}
		windows = append(windows, out.Window)
	}
	want := []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second, 120 * time.Second}
	for i := range want {
		if windows[i] != want[i] {
			t.Errorf("window %d = %s, want %s", i+1, windows[i], want[i])
		}
	}
}

func TestBackoffHoldsUntilTheWindowClearsAndAnExitCountsOnce(t *testing.T) {
	b := testBackoff(t)
	if _, err := b.Observe("anthropic", "r/1", ExitRateLimited, noon); err != nil {
		t.Fatal(err)
	}
	if again, _ := b.Observe("anthropic", "r/1", ExitRateLimited, noon); again.Counted {
		t.Error("the same exit was counted twice")
	}
	if _, held, _ := b.Held("anthropic", noon.Add(29*time.Second)); !held {
		t.Error("not held inside the window")
	}
	if _, held, _ := b.Held("anthropic", noon.Add(30*time.Second)); held {
		t.Error("held after the window")
	}
	if _, held, _ := b.Held("openai-codex", noon); held {
		t.Error("another provider is held")
	}
	// A restart reads the same ledger.
	if _, held, _ := (&Backoff{Path: b.Path, Base: b.Base, Max: b.Max}).Held("anthropic", noon.Add(time.Second)); !held {
		t.Error("the backoff did not survive a reload")
	}
}

func TestBackoffCleanExitResetsTheCount(t *testing.T) {
	b := testBackoff(t)
	for i, key := range []string{"r/1", "r/2"} {
		if _, err := b.Observe("anthropic", key, ExitRateLimited, noon.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Observe("anthropic", "r/3", ExitClean, noon.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, held, _ := b.Held("anthropic", noon.Add(3*time.Second)); held {
		t.Error("still held after a clean completion")
	}
	out, _ := b.Observe("anthropic", "r/4", ExitRateLimited, noon.Add(time.Minute))
	if out.Consecutive != 1 || out.Window != 30*time.Second {
		t.Errorf("after the reset: %+v, want the base window again", out)
	}
}

func TestBackoffJitterNeverExceedsTheWindow(t *testing.T) {
	b := testBackoff(t)
	b.Jitter = func() float64 { return 0.99 }
	out, _ := b.Observe("anthropic", "r/1", ExitRateLimited, noon)
	if out.Window >= 30*time.Second || out.Window < 24*time.Second {
		t.Errorf("jittered window = %s, want within [24s, 30s)", out.Window)
	}
}

func TestBackoffLedgerLivesOutsideTheUsageDirectory(t *testing.T) {
	state := t.TempDir()
	b := NewBackoff(state, 30, 120)
	if _, err := b.Observe("anthropic", "r/1", ExitRateLimited, noon); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(state, "budget", "api-backoff.json")); err != nil {
		t.Errorf("ledger missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(state, "usage")); !os.IsNotExist(err) {
		t.Errorf("usage dir stat err = %v, want not-exist", err)
	}
}

func TestBackoffClassifiesWorkerExits(t *testing.T) {
	cases := []struct {
		name string
		e    events.Event
		want Exit
	}{
		{"429 by reason", events.Event{Event: events.WorkerFinished, Data: map[string]any{"reason": "rate_limited", "exit_code": 1}}, ExitRateLimited},
		{"429 by flag on a failure", events.Event{Event: events.WorkerFailed, Data: map[string]any{"rate_limited": true}}, ExitRateLimited},
		{"clean", events.Event{Event: events.WorkerFinished, Data: map[string]any{"exit_code": 0}}, ExitClean},
		{"other failure", events.Event{Event: events.WorkerFinished, Data: map[string]any{"exit_code": 2}}, ExitOther},
		{"not an exit", events.Event{Event: events.WorkerStarted, Data: map[string]any{"exit_code": 0}}, ExitOther},
	}
	for _, c := range cases {
		if got := Classify(c.e); got != c.want {
			t.Errorf("%s: Classify = %d, want %d", c.name, got, c.want)
		}
	}
}
