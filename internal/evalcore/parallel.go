package evalcore

import (
	"context"
	"sync"
)

// MaxParallelWorkers caps RunParallel's worker pool.
const MaxParallelWorkers = 8

// ParallelResult is one trial of a RunParallel batch: Index is its position
// in the input specs, and Output and Err are what the Runner returned (Err is
// the context's error for a trial never started because ctx was done).
type ParallelResult struct {
	Index  int
	Output TrialOutput
	Err    error
}

// RunParallel runs specs on r with a bounded pool of workers (clamped to
// [1, MaxParallelWorkers]) and returns one result per spec in input order.
// onDone, when non-nil, is called exactly once per spec as it finishes,
// never concurrently, so a caller can persist results incrementally. Once
// ctx is done no further trial starts; the rest finish with ctx's error.
func RunParallel(ctx context.Context, r Runner, specs []TrialSpec, workers int, onDone func(ParallelResult)) []ParallelResult {
	workers = max(1, min(workers, MaxParallelWorkers, len(specs)))
	results := make([]ParallelResult, len(specs))
	jobs := make(chan int)
	var mu sync.Mutex
	finish := func(res ParallelResult) {
		mu.Lock()
		defer mu.Unlock()
		results[res.Index] = res
		if onDone != nil {
			onDone(res)
		}
	}
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if err := ctx.Err(); err != nil {
					finish(ParallelResult{Index: i, Err: err})
					continue
				}
				out, err := r.Run(ctx, specs[i])
				finish(ParallelResult{Index: i, Output: out, Err: err})
			}
		}()
	}
	for i := range specs {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return results
}
