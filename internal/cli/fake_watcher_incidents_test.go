package cli

import (
	"context"
	"slices"
	"sync"

	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
)

// fakeWatcherIncidentBackend implements hubserver.IncidentBackend for CLI
// hub-mode tests backed by a real hubserver and SQLite hubstore.
type fakeWatcherIncidentBackend struct {
	mu        sync.Mutex
	checks    map[string]string // checkName -> hubRepoID
	runners   []hubserver.IncidentRunner
	triggered []string
}

func (f *fakeWatcherIncidentBackend) CheckRepo(_ context.Context, name string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	repo, ok := f.checks[name]
	return repo, ok
}

func (f *fakeWatcherIncidentBackend) RunCheck(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.triggered = append(f.triggered, name)
	return nil
}

func (f *fakeWatcherIncidentBackend) ResolveIncident(context.Context, string, string, string) (hubstore.Incident, error) {
	return hubstore.Incident{}, hubserver.ErrIncidentUnavailable
}

func (f *fakeWatcherIncidentBackend) SuppressIncident(context.Context, string, string, string) (hubstore.Incident, error) {
	return hubstore.Incident{}, hubserver.ErrIncidentUnavailable
}

func (f *fakeWatcherIncidentBackend) Remediate(context.Context, string, string, map[string]any) error {
	return hubserver.ErrIncidentUnavailable
}

func (f *fakeWatcherIncidentBackend) Runners() []hubserver.IncidentRunner {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.runners)
}

func (f *fakeWatcherIncidentBackend) triggeredChecks() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.triggered)
}
