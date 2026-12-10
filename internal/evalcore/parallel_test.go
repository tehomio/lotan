package evalcore

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gateRunner tracks peak concurrency and echoes each spec's ID.
type gateRunner struct {
	running, peak atomic.Int32
	calls         atomic.Int32
}

func (g *gateRunner) Run(_ context.Context, s TrialSpec) (TrialOutput, error) {
	g.calls.Add(1)
	n := g.running.Add(1)
	for {
		p := g.peak.Load()
		if n <= p || g.peak.CompareAndSwap(p, n) {
			break
		}
	}
	time.Sleep(5 * time.Millisecond)
	g.running.Add(-1)
	return TrialOutput{Status: StatusOK, FinalText: s.ID}, nil
}

func TestRunParallelCapsWorkersAndKeepsInputOrder(t *testing.T) {
	specs := make([]TrialSpec, 40)
	for i := range specs {
		specs[i] = TrialSpec{ID: string(rune('A' + i))}
	}
	for _, tc := range []struct{ workers, peak int32 }{{0, 1}, {3, 3}, {50, MaxParallelWorkers}} {
		g := &gateRunner{}
		var inDone, maxInDone atomic.Int32
		var mu sync.Mutex
		seen := map[int]int{}
		res := RunParallel(context.Background(), g, specs, int(tc.workers), func(r ParallelResult) {
			if inDone.Add(1) > 1 {
				maxInDone.Store(2)
			}
			mu.Lock()
			seen[r.Index]++
			mu.Unlock()
			inDone.Add(-1)
		})
		if p := g.peak.Load(); p > tc.peak || (tc.peak > 1 && p < 2) {
			t.Errorf("workers=%d: peak concurrency %d, want at most %d", tc.workers, p, tc.peak)
		}
		if maxInDone.Load() > 1 {
			t.Errorf("workers=%d: onDone ran concurrently", tc.workers)
		}
		for i, r := range res {
			if r.Index != i || r.Err != nil || r.Output.FinalText != specs[i].ID || seen[i] != 1 {
				t.Errorf("workers=%d: result %d = %+v (onDone %d times)", tc.workers, i, r, seen[i])
			}
		}
	}
}

func TestRunParallelStartsNothingAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	g := &gateRunner{}
	done := 0
	res := RunParallel(ctx, g, make([]TrialSpec, 5), 4, func(ParallelResult) { done++ })
	if g.calls.Load() != 0 || done != 5 {
		t.Fatalf("runner called %d times, onDone %d times; want 0 and 5", g.calls.Load(), done)
	}
	for _, r := range res {
		if !errors.Is(r.Err, context.Canceled) {
			t.Errorf("result %d err = %v, want context.Canceled", r.Index, r.Err)
		}
	}
}
