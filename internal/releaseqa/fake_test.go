package releaseqa_test

import (
	"context"
	"os"
	"sync"

	"github.com/tehomio/lotan/internal/evalcore"
)

type fakeRunner struct {
	mu          sync.Mutex
	calls       []evalcore.TrialSpec
	fixtureBody map[string]string
	finalText   string
	status      string
	errText     string
	usage       evalcore.Usage
	runErr      error
	onRun       func(spec evalcore.TrialSpec)
}

func (f *fakeRunner) Name() string { return "fake" }

func (f *fakeRunner) Run(_ context.Context, spec evalcore.TrialSpec) (evalcore.TrialOutput, error) {
	f.mu.Lock()
	f.calls = append(f.calls, spec)
	f.fixtureBody = make(map[string]string, len(spec.Fixtures))
	for _, fx := range spec.Fixtures {
		if raw, err := os.ReadFile(fx.Src); err == nil {
			f.fixtureBody[fx.Rel] = string(raw)
		}
	}
	onRun := f.onRun
	finalText := f.finalText
	status := f.status
	errText := f.errText
	usage := f.usage
	runErr := f.runErr
	f.mu.Unlock()

	if onRun != nil {
		onRun(spec)
	}
	if runErr != nil {
		return evalcore.TrialOutput{}, runErr
	}
	if status == "" {
		status = evalcore.StatusOK
	}
	return evalcore.TrialOutput{
		Status:    status,
		FinalText: finalText,
		Error:     errText,
		WallMS:    15,
		Turns:     1,
		Usage:     usage,
	}, nil
}

func (f *fakeRunner) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}
