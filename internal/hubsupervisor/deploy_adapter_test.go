package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

func TestServerDeploySourceBlanketAuthDeployHoldAndAttestation(t *testing.T) {
	ctx := context.Background()
	bare, headSHA := initBareUpstream(t, "")
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{
		HubRepoID: repoID, RepoName: "tehomio/alpha", GitRemoteURL: bare, DefaultBranch: "main",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutDrain(ctx, hubstore.Drain{
		HubRepoID: repoID, BeadID: "dep-b1", Kind: string(drains.KindBead), SetAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	tracker := newFakeDoltTracker("dep",
		beads.Record{ID: "dep-b1", Title: "Deploy API", Labels: []string{"deploy"}},
	)
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	src := &hubsupervisor.ServerDeploySource{
		Store:    st,
		Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
		Mirrors:  &hubcloseout.Mirrors{Dir: t.TempDir()},
		Now:      func() time.Time { return now },
	}

	firstBead := func(t *testing.T) supervisorflows.DeployBead {
		t.Helper()
		list, err := src.Deploys(ctx)
		if err != nil || len(list) != 1 {
			t.Fatalf("Deploys = %+v, %v; want 1 bead", list, err)
		}
		return list[0]
	}

	// Initially: no blanket grant and no deploy_hold.
	d := firstBead(t)
	if d.DeployHold || d.BlanketAuth != nil {
		t.Fatalf("initial DeployBead = hold=%v blanket=%+v; want false, nil", d.DeployHold, d.BlanketAuth)
	}

	// Active expiring grant + deploy_hold toggle are both reflected live.
	exp := now.Add(2 * time.Hour)
	grant, err := st.PutDeployAuth(ctx, hubstore.DeployAuth{
		HubRepoID: repoID, GrantID: "grant-1", GrantedBy: "alice",
		GrantedAt: now, ExpiresAt: &exp, Note: "release window",
	})
	if err != nil {
		t.Fatal(err)
	}
	d = firstBead(t)
	if d.DeployHold {
		t.Fatalf("DeployHold = true, want false")
	}
	if d.BlanketAuth == nil || d.BlanketAuth.GrantID != grant.GrantID || d.BlanketAuth.GrantedBy != "alice" ||
		!d.BlanketAuth.ExpiresAt.Equal(exp) || d.BlanketAuth.Note != "release window" || d.BlanketAuth.NoExpiry {
		t.Fatalf("BlanketAuth = %+v, want active grant-1", d.BlanketAuth)
	}

	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
		HubRepoID: repoID, Mode: hubstore.ModePatchOnly, DeployHold: true, HoldReason: "incident",
	}); err != nil {
		t.Fatal(err)
	}
	d = firstBead(t)
	if !d.DeployHold {
		t.Fatalf("DeployHold = false after UpsertReleaseTrain, want true")
	}

	// Expiry fails closed at the boundary.
	now = exp
	d = firstBead(t)
	if d.BlanketAuth != nil {
		t.Fatalf("BlanketAuth at expiry = %+v, want nil", d.BlanketAuth)
	}

	// No-expiry grant is active until revoked, then fails closed.
	if _, err := st.PutDeployAuth(ctx, hubstore.DeployAuth{
		HubRepoID: repoID, GrantID: "grant-2", GrantedBy: "bob",
		GrantedAt: now, NoExpiry: true, Note: "standing window",
	}); err != nil {
		t.Fatal(err)
	}
	d = firstBead(t)
	if d.BlanketAuth == nil || d.BlanketAuth.GrantID != "grant-2" || !d.BlanketAuth.NoExpiry {
		t.Fatalf("BlanketAuth no-expiry = %+v, want grant-2 NoExpiry=true", d.BlanketAuth)
	}
	if _, revoked, err := st.RevokeDeployAuth(ctx, repoID, "bob", "done", now.Add(time.Minute)); err != nil || !revoked {
		t.Fatalf("RevokeDeployAuth = %v, %v; want revoked=true", revoked, err)
	}
	d = firstBead(t)
	if d.BlanketAuth != nil {
		t.Fatalf("BlanketAuth after revoke = %+v, want nil", d.BlanketAuth)
	}

	// AttestDeploy with DecidedBy=="blanket" records grant provenance in metadata and comment.
	att := supervisorflows.DeployAttestation{
		Schema:     supervisorflows.DeployAttestationSchema,
		ApprovalID: "deploy-dep-b1",
		Verdict:    string(supervisorflows.DeployApproved),
		DecidedBy:  supervisorflows.DeployDecidedByBlanket,
		ApprovedAt: now,
		GrantID:    "grant-1",
		GrantedBy:  "alice",
		GrantedAt:  now.Add(-time.Hour),
		ExpiresAt:  exp,
		Note:       "release window",
		Scope:      supervisorflows.DeployApprovalScope{Repo: repoID, Bead: "dep-b1", Commit: headSHA},
	}
	if _, err := src.AttestDeploy(ctx, d, att); err != nil {
		t.Fatalf("AttestDeploy = %v", err)
	}
	rec, err := tracker.Show("dep-b1")
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(rec.Metadata, &meta); err != nil {
		t.Fatalf("unmarshal metadata: %v", err)
	}
	var stored supervisorflows.DeployAttestation
	if err := json.Unmarshal(meta[supervisorflows.DeployAttestationMetadataKey], &stored); err != nil {
		t.Fatalf("unmarshal attestation: %v", err)
	}
	if stored.DecidedBy != supervisorflows.DeployDecidedByBlanket || stored.GrantID != "grant-1" || stored.GrantedBy != "alice" {
		t.Fatalf("stored attestation = %+v, want blanket grant-1 by alice", stored)
	}
	comments := tracker.getComments("dep-b1")
	if len(comments) != 1 {
		t.Fatalf("comments = %v, want 1", comments)
	}
	for _, want := range []string{"decided_by=blanket", "grant_id=grant-1", "granted_by=alice"} {
		if !strings.Contains(comments[0], want) {
			t.Errorf("attestation comment %q missing %q", comments[0], want)
		}
	}
}
