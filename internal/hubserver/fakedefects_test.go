package hubserver

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/hubstore"
)

// fakeDefectWebhooks is a DefectWebhookHandler over a real hub store: it
// authenticates per-source secrets and records every event as a defect and a
// defect event row, so the read routes show what an ingest stored.
type fakeDefectWebhooks struct {
	mu      sync.Mutex
	st      hubstore.Store
	secrets map[string]string
	kinds   map[string]defects.SourceKind
	repos   map[string]string
}

func newFakeDefectWebhooks(st hubstore.Store) *fakeDefectWebhooks {
	return &fakeDefectWebhooks{
		st: st, secrets: map[string]string{}, kinds: map[string]defects.SourceKind{}, repos: map[string]string{},
	}
}

// add configures source with its secret, mapper and target repository.
func (f *fakeDefectWebhooks) add(source, secret string, kind defects.SourceKind, repo string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.secrets[source], f.kinds[source], f.repos[source] = secret, kind, repo
}

func (f *fakeDefectWebhooks) Authenticate(_ context.Context, source, token string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	want, ok := f.secrets[source]
	if !ok || want == "" {
		return false, nil
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1, nil
}

func (f *fakeDefectWebhooks) AllowsSupervisor(_ context.Context, source string, allowsRepo func(string) bool) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	repo, ok := f.repos[source]
	return ok && allowsRepo(repo), nil
}

func (f *fakeDefectWebhooks) Mapper(source string) (defects.SourceKind, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k, ok := f.kinds[source]
	return k, ok
}

func (f *fakeDefectWebhooks) IngestDefectEvents(ctx context.Context, source string, events []defects.Event) (DefectIngestSummary, error) {
	f.mu.Lock()
	repo := f.repos[source]
	f.mu.Unlock()
	sum := DefectIngestSummary{HubRepoID: repo}
	for _, ev := range events {
		payload, err := json.Marshal(ev)
		if err != nil {
			return sum, err
		}
		d, err := f.st.UpsertDefect(ctx, hubstore.Defect{
			DefectID: "def-" + ev.Fingerprint, HubRepoID: repo, Fingerprint: ev.Fingerprint, SourceKind: string(ev.SourceKind),
			Severity: string(ev.Severity), Status: string(defects.DefectOpen), Title: ev.Title, OccurrenceCount: 1,
			FirstSeenAt: ev.OccurredAt, LastSeenAt: ev.OccurredAt,
		})
		if err != nil {
			return sum, err
		}
		if err := f.st.AppendDefectEvent(ctx, hubstore.DefectEvent{
			EventID: ev.EventID, DefectID: d.DefectID, HubRepoID: repo, Source: source, SourceKind: string(ev.SourceKind),
			Fingerprint: ev.Fingerprint, Severity: string(ev.Severity), OccurredAt: ev.OccurredAt, IngestedAt: time.Now().UTC(),
			PayloadJSON: string(payload),
		}); err != nil {
			return sum, err
		}
		sum.Items = append(sum.Items, DefectIngestItem{DefectID: d.DefectID, Fingerprint: d.Fingerprint, Status: d.Status})
	}
	return sum, nil
}

// fakeDefectsBackend is a DefectsBackend with a fixed breaker state that
// records the resumes and deploy regressions it is told of.
type fakeDefectsBackend struct {
	mu          sync.Mutex
	status      DefectsStatus
	resumed     []string
	regressions []hubstore.DeploySoak
}

func (f *fakeDefectsBackend) Status(context.Context, string) (DefectsStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status, nil
}

func (f *fakeDefectsBackend) Resume(_ context.Context, hubRepoID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumed = append(f.resumed, hubRepoID)
	f.status.StormPaused, f.status.Halted = false, false
	return nil
}

func (f *fakeDefectsBackend) DeployRegression(_ context.Context, _ string, soak hubstore.DeploySoak, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.regressions = append(f.regressions, soak)
	return nil
}

func (f *fakeDefectsBackend) resumes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.resumed...)
}

func (f *fakeDefectsBackend) regressed() []hubstore.DeploySoak {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]hubstore.DeploySoak(nil), f.regressions...)
}
