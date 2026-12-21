package hubserver

import (
	"context"
	"crypto/subtle"
	"slices"
	"sync"

	"github.com/tehomio/lotan/internal/supervisorflows"
)

type webhookDelivery struct {
	Source string
	Msgs   []supervisorflows.AlertsFeedMessage
}

// fakeAlertWebhookHandler is a thread-safe AlertWebhookHandler for HTTP tests.
type fakeAlertWebhookHandler struct {
	mu             sync.Mutex
	secrets        map[string]string
	sourceRepos    map[string][]string
	authErr        error
	allowsErr      error
	ingestErr      error
	ingestResultFn func(source string, msgs []supervisorflows.AlertsFeedMessage) (supervisorflows.AlertsIngestResult, error)
	deliveries     []webhookDelivery
}

func newFakeAlertWebhookHandler(secrets map[string]string, sourceRepos map[string][]string) *fakeAlertWebhookHandler {
	return &fakeAlertWebhookHandler{
		secrets:     secrets,
		sourceRepos: sourceRepos,
	}
}

func (f *fakeAlertWebhookHandler) Authenticate(_ context.Context, source, token string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.authErr != nil {
		return false, f.authErr
	}
	want, ok := f.secrets[source]
	if !ok || want == "" {
		return false, nil
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1, nil
}

func (f *fakeAlertWebhookHandler) AllowsSupervisor(_ context.Context, source string, allowsRepo func(string) bool) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.allowsErr != nil {
		return false, f.allowsErr
	}
	repos, ok := f.sourceRepos[source]
	if !ok || len(repos) == 0 {
		return false, nil
	}
	for _, r := range repos {
		if !allowsRepo(r) {
			return false, nil
		}
	}
	return true, nil
}

func (f *fakeAlertWebhookHandler) Ingest(_ context.Context, source string, msgs []supervisorflows.AlertsFeedMessage) (supervisorflows.AlertsIngestResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ingestErr != nil {
		return supervisorflows.AlertsIngestResult{}, f.ingestErr
	}
	cloned := slices.Clone(msgs)
	f.deliveries = append(f.deliveries, webhookDelivery{Source: source, Msgs: cloned})
	if f.ingestResultFn != nil {
		return f.ingestResultFn(source, cloned)
	}
	wakes := make([]supervisorflows.WakeException, 0, len(cloned))
	for _, m := range cloned {
		if m.State == "firing" {
			wakes = append(wakes, supervisorflows.WakeException{Kind: supervisorflows.AlertsWakeNewAlert})
		}
	}
	return supervisorflows.AlertsIngestResult{
		Received:  len(cloned),
		Processed: len(cloned),
		Wakes:     wakes,
	}, nil
}

func (f *fakeAlertWebhookHandler) recorded() []webhookDelivery {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.deliveries)
}
