package hubserver

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

// putSession stores an OIDC session for subject created at created that
// expires at expires, and revokes it at revoked unless revoked is zero.
func putSession(t *testing.T, st hubstore.Store, subject string, created, expires, revoked time.Time) {
	t.Helper()
	ctx := context.Background()
	_, hash, err := hubstore.NewSessionSecret()
	if err != nil {
		t.Fatal(err)
	}
	sess, err := st.CreateSession(ctx, hubstore.NewSession{
		IDHash: hash, Subject: subject, Username: subject, Role: hubstore.RoleAdmin, Host: hostA,
		IdleTimeout: expires.Sub(created), AbsoluteExpiresAt: expires, Now: created,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !revoked.IsZero() {
		if err := st.RevokeSession(ctx, sess.SessionID, revoked); err != nil {
			t.Fatal(err)
		}
	}
}

func sessionSubjects(t *testing.T, st hubstore.Store) map[string]bool {
	t.Helper()
	all, err := st.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, s := range all {
		out[s.Subject] = true
	}
	return out
}

// With OIDC sign-in on, the hub prunes sessions that ended more than a
// retention ago, at start and on every tick, keeps live and recently ended
// ones, and stops pruning when it shuts down.
func TestHubPrunesEndedOIDCSessionsPeriodically(t *testing.T) {
	ticks := make(chan time.Time)
	t.Cleanup(func() { // runs after the hub has shut down
		select {
		case ticks <- time.Time{}:
			t.Errorf("the session prune still ran after the hub shut down")
		default:
		}
	})
	h := startOIDCHub(t, "", Options{SessionPruneTicks: ticks})
	now := h.clock.Now()
	day := 24 * time.Hour
	putSession(t, h.st, "sub-live", now.Add(-time.Hour), now.Add(time.Hour), time.Time{})
	putSession(t, h.st, "sub-ended-recently", now.Add(-2*time.Hour), now.Add(time.Hour), now.Add(-time.Hour))
	putSession(t, h.st, "sub-expired-long-ago", now.Add(-3*day), now.Add(-2*day), time.Time{})
	putSession(t, h.st, "sub-revoked-long-ago", now.Add(-3*day), now.Add(time.Hour), now.Add(-2*day))

	// The second send returns only once the first tick's prune is done.
	tick := func() {
		t.Helper()
		for range 2 {
			select {
			case ticks <- now:
			case <-time.After(10 * time.Second):
				t.Fatal("the hub with OIDC sign-in runs no session prune")
			}
		}
	}
	tick()
	got := sessionSubjects(t, h.st)
	if !got["sub-live"] || !got["sub-ended-recently"] || got["sub-expired-long-ago"] || got["sub-revoked-long-ago"] {
		t.Fatalf("sessions after a prune = %v, want only the live and recently ended ones", got)
	}

	// The recently ended session goes once its retention has passed.
	h.clock.advance(sessionPruneAfter)
	tick()
	got = sessionSubjects(t, h.st)
	if got["sub-ended-recently"] || !got["sub-live"] {
		t.Fatalf("sessions after the retention passed = %v, want the ended session pruned", got)
	}
}

// Without OIDC sign-in the hub runs no session prune: a stored ended session
// stays and the prune tick is never taken.
func TestHubWithoutOIDCDoesNotPruneSessions(t *testing.T) {
	ticks := make(chan time.Time, 1)
	ticks <- time.Time{}
	st := openTestStore(t)
	clock := &testClock{now: time.Now()}
	putSession(t, st, "sub-expired-long-ago", clock.Now().Add(-72*time.Hour), clock.Now().Add(-48*time.Hour), time.Time{})
	t.Cleanup(func() { // runs after the hub has shut down
		if len(ticks) != 1 {
			t.Errorf("the hub without OIDC took a session prune tick")
		}
		if got := sessionSubjects(t, st); !got["sub-expired-long-ago"] {
			t.Errorf("the hub without OIDC pruned sessions: %v", got)
		}
	})
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, Now: clock.Now, SessionPruneTicks: ticks})
	if code, _ := apiJSON(t, http.MethodGet, base+"/api/v1/clients", testToken, ""); code != http.StatusOK {
		t.Fatalf("GET clients = %d, want 200", code)
	}
}
