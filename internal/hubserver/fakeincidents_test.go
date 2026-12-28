package hubserver

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

// fakeIncidentBackend is the incident engine stand-in: resolving and
// suppressing write through the (Notify)Store like the real coordinator, and
// every call is recorded with the actor the route passed.
type fakeIncidentBackend struct {
	st hubstore.Store

	mu      sync.Mutex
	checks  map[string]string // check name -> hub repo id
	runners []IncidentRunner
	// runCheckErr and remediateErr are returned by RunCheck and Remediate.
	runCheckErr, remediateErr error
	calls                     []string
	remediateParams           []map[string]any
}

func newFakeIncidentBackend(st hubstore.Store) *fakeIncidentBackend {
	return &fakeIncidentBackend{st: st, checks: map[string]string{}}
}

func (f *fakeIncidentBackend) record(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

// recorded is a copy of the recorded calls.
func (f *fakeIncidentBackend) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeIncidentBackend) CheckRepo(_ context.Context, name string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	repo, ok := f.checks[name]
	return repo, ok
}

func (f *fakeIncidentBackend) RunCheck(_ context.Context, name string) error {
	f.record("run-check %s", name)
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runCheckErr
}

func (f *fakeIncidentBackend) ResolveIncident(ctx context.Context, id, actor, note string) (hubstore.Incident, error) {
	f.record("resolve %s by %s: %s", id, actor, note)
	return f.st.ResolveIncident(ctx, id, actor, note, time.Now().UTC())
}

func (f *fakeIncidentBackend) SuppressIncident(ctx context.Context, id, actor, note string) (hubstore.Incident, error) {
	f.record("suppress %s by %s: %s", id, actor, note)
	inc, err := f.st.GetIncident(ctx, id)
	if err != nil {
		return inc, err
	}
	inc.Status, inc.SuppressedBy = "suppressed", actor
	return inc, f.st.UpdateIncident(ctx, inc)
}

func (f *fakeIncidentBackend) Remediate(_ context.Context, id, actor string, params map[string]any) error {
	f.record("remediate %s by %s", id, actor)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.remediateParams = append(f.remediateParams, params)
	return f.remediateErr
}

func (f *fakeIncidentBackend) Runners() []IncidentRunner {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.runners)
}
