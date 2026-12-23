package releasegolden_test

import (
	"context"
	"sync"

	"github.com/tehomio/lotan/internal/evalcore"
)

type fakeRunner struct {
	mu    sync.Mutex
	calls []evalcore.TrialSpec
	usage evalcore.Usage
	pass  bool
}

func (f *fakeRunner) Name() string { return "fake" }

func (f *fakeRunner) Run(_ context.Context, spec evalcore.TrialSpec) (evalcore.TrialOutput, error) {
	f.mu.Lock()
	f.calls = append(f.calls, spec)
	u := f.usage
	pass := f.pass
	f.mu.Unlock()

	if u.Input == 0 && u.Output == 0 && u.TotalTokens == 0 {
		u = evalcore.Usage{Input: 1000, Output: 500, TotalTokens: 1500}
	}
	graders := make([]evalcore.GraderResult, 0, len(spec.Graders))
	for _, g := range spec.Graders {
		code := 0
		if !pass {
			code = 1
		}
		graders = append(graders, evalcore.GraderResult{ID: g.ID, Passed: pass, ExitCode: code})
	}
	return evalcore.TrialOutput{
		Status:    evalcore.StatusOK,
		FinalText: "ok",
		WallMS:    12,
		Turns:     1,
		Usage:     u,
		Graders:   graders,
	}, nil
}

func (f *fakeRunner) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}
