package model

import (
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
)

func TestDeployAuthFold_GrantReplaceAndRevoke(t *testing.T) {
	t0 := "2026-07-28T12:00:00Z"
	exp1 := "2026-07-28T14:00:00Z"
	exp2 := "2026-07-28T16:00:00Z"

	evts := []events.Event{
		{
			Seq:   1,
			TS:    t0,
			Actor: events.ActorScheduler,
			Event: events.DeployAuthGranted,
			Data: map[string]any{
				events.DeployAuthGrantIDKey:   "grant-a",
				events.DeployAuthGrantedByKey: "alice",
				events.DeployAuthExpiresAtKey: exp1,
				events.DeployAuthNoteKey:      "first",
			},
		},
		{
			Seq:   2,
			TS:    "2026-07-28T12:05:00Z",
			Actor: events.ActorScheduler,
			Event: events.DeployAuthRevoked,
			Data: map[string]any{
				events.DeployAuthGrantIDKey:   "grant-a",
				events.DeployAuthRevokedByKey: "alice",
				events.DeployAuthReasonKey:    "done",
			},
		},
		{
			Seq:   3,
			TS:    "2026-07-28T12:10:00Z",
			Actor: events.ActorScheduler,
			Event: events.DeployAuthGranted,
			Data: map[string]any{
				events.DeployAuthGrantIDKey:   "grant-b",
				events.DeployAuthGrantedByKey: "bob",
				events.DeployAuthExpiresAtKey: exp2,
				events.DeployAuthNoteKey:      "second",
			},
		},
		// Stale revoke for grant-a must be ignored.
		{
			Seq:   4,
			TS:    "2026-07-28T12:15:00Z",
			Actor: events.ActorScheduler,
			Event: events.DeployAuthRevoked,
			Data: map[string]any{
				events.DeployAuthGrantIDKey:   "grant-a",
				events.DeployAuthRevokedByKey: "alice",
				events.DeployAuthReasonKey:    "stale",
			},
		},
	}

	state := Replay("_scheduler", evts)
	if state.DeployAuth == nil {
		t.Fatal("DeployAuth = nil, want grant-b")
	}
	if state.DeployAuth.GrantID != "grant-b" || state.DeployAuth.RevokedAt != "" {
		t.Fatalf("after stale revoke: got %+v, want active grant-b", state.DeployAuth)
	}

	// Revoke with empty grant_id revokes the active grant.
	evts = append(evts, events.Event{
		Seq:   5,
		TS:    "2026-07-28T12:20:00Z",
		Actor: events.ActorScheduler,
		Event: events.DeployAuthRevoked,
		Data: map[string]any{
			events.DeployAuthRevokedByKey: "bob",
			events.DeployAuthReasonKey:    "finished",
		},
	})
	state = Replay("_scheduler", evts)
	if state.DeployAuth.RevokedAt != "2026-07-28T12:20:00Z" || state.DeployAuth.RevokeNote != "finished" {
		t.Fatalf("after empty-grant_id revoke: got %+v", state.DeployAuth)
	}
}

func TestDeployAuth_ActiveAtAndStatusAt(t *testing.T) {
	exp := time.Date(2026, 7, 28, 14, 0, 0, 0, time.UTC)

	var nilAuth *DeployAuth
	if nilAuth.ActiveAt(exp) || nilAuth.StatusAt(exp) != "none" {
		t.Fatalf("nil DeployAuth: ActiveAt=%v StatusAt=%q", nilAuth.ActiveAt(exp), nilAuth.StatusAt(exp))
	}

	timed := &DeployAuth{GrantID: "g1", ExpiresAt: exp.Format(time.RFC3339)}
	if !timed.ActiveAt(exp.Add(-time.Second)) || timed.StatusAt(exp.Add(-time.Second)) != "active" {
		t.Fatalf("before expiry: ActiveAt=%v StatusAt=%q", timed.ActiveAt(exp.Add(-time.Second)), timed.StatusAt(exp.Add(-time.Second)))
	}
	if timed.ActiveAt(exp) || timed.StatusAt(exp) != "expired" {
		t.Fatalf("at expiry: ActiveAt=%v StatusAt=%q", timed.ActiveAt(exp), timed.StatusAt(exp))
	}
	if timed.ActiveAt(exp.Add(time.Second)) || timed.StatusAt(exp.Add(time.Second)) != "expired" {
		t.Fatalf("after expiry: ActiveAt=%v StatusAt=%q", timed.ActiveAt(exp.Add(time.Second)), timed.StatusAt(exp.Add(time.Second)))
	}

	noExp := &DeployAuth{GrantID: "g2", NoExpiry: true}
	if !noExp.ActiveAt(exp.Add(24*time.Hour)) || noExp.StatusAt(exp.Add(24*time.Hour)) != "active" {
		t.Fatalf("no_expiry: ActiveAt=%v StatusAt=%q", noExp.ActiveAt(exp.Add(24*time.Hour)), noExp.StatusAt(exp.Add(24*time.Hour)))
	}

	malformed := &DeployAuth{GrantID: "g3", ExpiresAt: "not-a-timestamp"}
	if malformed.ActiveAt(exp) || malformed.StatusAt(exp) != "expired" {
		t.Fatalf("malformed expires_at: ActiveAt=%v StatusAt=%q", malformed.ActiveAt(exp), malformed.StatusAt(exp))
	}

	revoked := &DeployAuth{GrantID: "g4", NoExpiry: true, RevokedAt: exp.Format(time.RFC3339)}
	if revoked.ActiveAt(exp) || revoked.StatusAt(exp) != "revoked" {
		t.Fatalf("revoked: ActiveAt=%v StatusAt=%q", revoked.ActiveAt(exp), revoked.StatusAt(exp))
	}
}

func TestBoard_ForDomainPreservesDeployAuth(t *testing.T) {
	auth := &DeployAuth{GrantID: "g1", NoExpiry: true}
	b := Board{DeployAuth: auth, Runs: map[string]RunState{}}
	narrowed := b.ForDomain("lotan")
	if narrowed.DeployAuth != auth {
		t.Fatalf("ForDomain dropped DeployAuth: got %+v, want %+v", narrowed.DeployAuth, auth)
	}
}
