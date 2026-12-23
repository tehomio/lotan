package skilleval

import (
	"context"
	"sort"
	"sync"
	"time"
)

// fakeRunner is a concurrency-safe scripted Runner: it holds every trial for
// hold, answers with out, and records the specs it ran and the most trials
// it saw in flight at once. It reports version as its harness version
// (empty: unknown).
type fakeRunner struct {
	hold         time.Duration
	out          func(TrialSpec) TrialOutput
	version      string
	defaultModel string

	mu          sync.Mutex
	calls       []TrialSpec
	inFlight    int
	maxInFlight int
}

func (f *fakeRunner) Run(_ context.Context, s TrialSpec) (TrialOutput, error) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.inFlight++
	f.maxInFlight = max(f.maxInFlight, f.inFlight)
	f.mu.Unlock()
	time.Sleep(f.hold)
	f.mu.Lock()
	f.inFlight--
	f.mu.Unlock()
	return f.out(s), nil
}

func (f *fakeRunner) ran() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeRunner) Name() string { return "fake" }

func (f *fakeRunner) HarnessVersion() string { return f.version }

func (f *fakeRunner) DefaultModel(context.Context) string { return f.defaultModel }

// ranSkills are the distinct skills the runner's skill-bearing trials
// loaded, sorted.
func (f *fakeRunner) ranSkills() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := map[string]bool{}
	out := []string{}
	for _, s := range f.calls {
		if s.Skill != nil && !seen[s.Skill.Name] {
			seen[s.Skill.Name] = true
			out = append(out, s.Skill.Name)
		}
	}
	sort.Strings(out)
	return out
}

// preflightCounter is a fakeRunner that also counts preflight calls.
type preflightCounter struct {
	*fakeRunner
	preflights int
}

func (p *preflightCounter) Preflight(context.Context, []string) error {
	p.preflights++
	return nil
}

// modelRunner answers like passing and reports provider acme, model m, so
// its results are reuse candidates; failOn makes those skills' with_skill
// trials fail.
func modelRunner(version string, out func(TrialSpec) TrialOutput) *fakeRunner {
	if out == nil {
		out = passing(0)
	}
	return &fakeRunner{version: version, out: func(s TrialSpec) TrialOutput {
		o := out(s)
		o.Usage.Provider, o.Usage.Model = "acme", "m"
		return o
	}}
}
