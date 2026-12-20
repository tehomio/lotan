package hubsupervisor_test

import (
	"context"
	"sync"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// fakeSink is a WakeSink with one connected supervisor.
type fakeSink struct {
	mu    sync.Mutex
	wakes []*hubpb.SupervisorWake
}

func (s *fakeSink) SendSupervisorWake(_ context.Context, w *hubpb.SupervisorWake) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wakes = append(s.wakes, w)
	return 1, nil
}

func (s *fakeSink) got() []*hubpb.SupervisorWake {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*hubpb.SupervisorWake(nil), s.wakes...)
}

// attachableSink has no supervisor until attached is set.
type attachableSink struct {
	mu       sync.Mutex
	attached bool
	wakes    []*hubpb.SupervisorWake
}

func (s *attachableSink) SendSupervisorWake(_ context.Context, w *hubpb.SupervisorWake) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.attached {
		return 0, nil
	}
	s.wakes = append(s.wakes, w)
	return 1, nil
}

func (s *attachableSink) attach() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attached = true
}

func (s *attachableSink) got() []*hubpb.SupervisorWake {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*hubpb.SupervisorWake(nil), s.wakes...)
}

// fakeForges hands every repo the same scripted forge.
type fakeForges struct{ f *supervisorforge.FakeClient }

func (o fakeForges) WithForge(_ context.Context, hubRepoID string, fn func(supervisorforge.Client, string) error) error {
	return fn(o.f, hubRepoID)
}

// fakeTags scripts the newest release tag per repo.
type fakeTags map[string]string

func (t fakeTags) LatestReleaseTag(_ context.Context, repo hubstore.Repo) (string, error) {
	return t[repo.HubRepoID], nil
}

// fakeRenewer fails every renewal with err.
type fakeRenewer struct{ err error }

func (r fakeRenewer) Renew(context.Context) error { return r.err }

// fakeRunner records every deploy command and exits zero.
type fakeRunner struct {
	mu   sync.Mutex
	runs [][]string
}

func (r *fakeRunner) Run(argv []string, _ process.Options) (process.CommandResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs = append(r.runs, argv)
	return process.CommandResult{Argv: argv}, nil
}

func (r *fakeRunner) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.runs)
}

// fakeBeads records closed beads.
type fakeBeads struct{ closed []string }

func (b *fakeBeads) Close(beadID, _ string) error {
	b.closed = append(b.closed, beadID)
	return nil
}
