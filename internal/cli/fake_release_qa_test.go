package cli

import (
	"context"
	"sync"

	"github.com/tehomio/lotan/internal/evalcore"
)

type fakeReleaseQARunner struct {
	mu        sync.Mutex
	calls     []evalcore.TrialSpec
	finalText string
}

func (f *fakeReleaseQARunner) Name() string { return "fake" }

func (f *fakeReleaseQARunner) Run(_ context.Context, spec evalcore.TrialSpec) (evalcore.TrialOutput, error) {
	f.mu.Lock()
	f.calls = append(f.calls, spec)
	text := f.finalText
	f.mu.Unlock()
	return evalcore.TrialOutput{
		Status:    evalcore.StatusOK,
		FinalText: text,
		WallMS:    10,
		Turns:     1,
	}, nil
}
