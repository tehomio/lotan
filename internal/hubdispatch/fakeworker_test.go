package hubdispatch

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
)

const testRepo = "org/repo"

// harness is a Dispatcher over a temp SQLite hub store, a fake tracker and a
// settable clock, with workers whose Connect streams are recorded.
type harness struct {
	t       *testing.T
	ctx     context.Context
	store   hubstore.Store
	tracker *beads.Fake
	d       *Dispatcher

	mu     sync.Mutex
	now    time.Time
	inbox  map[string][]*hubpb.ConnectResponse // by client id
	detach map[string]func()                   // by client id
	hosts  map[string]string                   // worker host by client id, set before connect
	// versions is the worker client version by client id, set before connect.
	versions map[string]string
	session  int
}

func newHarness(t *testing.T, repos ReposConfig) *harness {
	t.Helper()
	return newHarnessWith(t, repos, nil)
}

// newHarnessWith is newHarness with tweak applied to the dispatcher Options.
func newHarnessWith(t *testing.T, repos ReposConfig, tweak func(*Options)) *harness {
	t.Helper()
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := &harness{
		t: t, ctx: ctx, store: st, tracker: beads.NewFake(),
		now:   time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC),
		inbox: map[string][]*hubpb.ConnectResponse{}, detach: map[string]func(){}, hosts: map[string]string{},
		versions: map[string]string{},
	}
	opts := Options{
		Store:    st,
		Trackers: func(hubstore.Repo) (beads.Client, error) { return h.tracker, nil },
		Repos:    repos,
		LeaseTTL: 5 * time.Minute, AckTimeout: 15 * time.Second,
		Now: func() time.Time {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.now
		},
	}
	if tweak != nil {
		tweak(&opts)
	}
	h.d, err = New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// repoWithDrains registers testRepo as a worker would and adds bead drains
// (kind "bead") or epic drains, in rank order.
func (h *harness) repoWithDrains(drains ...hubstore.Drain) {
	h.t.Helper()
	if _, err := h.d.ResolveRepo(h.ctx, testRepo, &hubpb.RepoTrackerInfo{DoltHost: "dolt", DoltDatabase: "repo"}); err != nil {
		h.t.Fatal(err)
	}
	for i, dr := range drains {
		dr.HubRepoID, dr.Rank, dr.SetAt = testRepo, i, h.now
		if dr.Kind == "" {
			dr.Kind = "bead"
		}
		if err := h.store.PutDrain(h.ctx, dr); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *harness) advance(d time.Duration) {
	h.mu.Lock()
	h.now = h.now.Add(d)
	h.mu.Unlock()
}

// connect attaches a worker stream (a fresh session each call) and reports
// its capacity; it returns the session id.
func (h *harness) connect(clientID string, freeSlots int32, caps *hubpb.WorkerCapabilities, held ...*hubpb.ActiveLeaseStatus) string {
	h.mu.Lock()
	h.session++
	session := clientID + "-s" + string(rune('0'+h.session))
	h.mu.Unlock()
	detach := h.d.Attach(Worker{
		ClientID: clientID, SessionID: session, HubRepoID: testRepo, Capabilities: caps, Host: h.hosts[clientID],
		ClientVersion: h.versions[clientID],
		Send: func(m *hubpb.ConnectResponse) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.inbox[clientID] = append(h.inbox[clientID], m)
			return nil
		},
	})
	h.mu.Lock()
	h.detach[clientID] = detach
	h.mu.Unlock()
	h.d.Capacity(h.ctx, clientID, session, &hubpb.WorkerCapacity{FreeSlots: freeSlots, ActiveLeases: held})
	return session
}

// disconnect drops the worker's Connect stream.
func (h *harness) disconnect(clientID string) {
	h.mu.Lock()
	detach := h.detach[clientID]
	h.mu.Unlock()
	detach()
}

func (h *harness) tick() {
	h.t.Helper()
	if err := h.d.Tick(h.ctx); err != nil {
		h.t.Fatalf("Tick: %v", err)
	}
}

// take removes and returns everything sent to clientID so far.
func (h *harness) take(clientID string) []*hubpb.ConnectResponse {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.inbox[clientID]
	delete(h.inbox, clientID)
	return out
}

func (h *harness) leases(clientID string) []*hubpb.DispatchLease {
	var out []*hubpb.DispatchLease
	for _, m := range h.take(clientID) {
		if l := m.GetDispatchLease(); l != nil {
			out = append(out, l)
		}
	}
	return out
}

func (h *harness) lease(id string) hubstore.Lease {
	h.t.Helper()
	l, err := h.store.GetLease(h.ctx, id)
	if err != nil {
		h.t.Fatal(err)
	}
	return l
}
