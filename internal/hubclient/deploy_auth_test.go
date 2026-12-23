package hubclient

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
)

func TestDeployAuthMirrorSaveLoadAndDisconnect(t *testing.T) {
	stateDir := t.TempDir()
	if got, want := HubStateDir(stateDir), filepath.Join(stateDir, "hub-state"); got != want {
		t.Fatalf("HubStateDir = %q, want %q", got, want)
	}
	if got, want := DeployAuthMirrorPath(stateDir), filepath.Join(stateDir, "hub-state", "deploy-auth.json"); got != want {
		t.Fatalf("DeployAuthMirrorPath = %q, want %q", got, want)
	}
	if HubStateDir("") != "" || DeployAuthMirrorPath("") != "" {
		t.Fatal("empty stateDir must yield empty paths")
	}

	// Missing mirror returns fs.ErrNotExist.
	if _, err := LoadDeployAuthMirror(stateDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("LoadDeployAuthMirror(missing) err = %v, want fs.ErrNotExist", err)
	}

	t0 := time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)
	state := &hubpb.DeployAuthState{
		HubRepoId:   "org/app",
		GrantId:     "grant-1",
		GrantedBy:   "alice",
		GrantedAt:   "2026-08-11T11:00:00Z",
		ExpiresAt:   "2026-08-11T15:00:00Z",
		NoExpiry:    false,
		Note:        "release window",
		DeployHold:  false,
		HoldReason:  "",
		Active:      true,
		Effective:   true,
		Status:      "active",
		EvaluatedAt: "2026-08-11T12:00:00Z",
	}
	if err := SaveDeployAuthMirror(stateDir, state, "45s", t0); err != nil {
		t.Fatalf("SaveDeployAuthMirror: %v", err)
	}

	// Directory is 0700, mirror file is 0600, and no temp files remain.
	dirInfo, err := os.Stat(HubStateDir(stateDir))
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("HubStateDir stat = %v, %v; want 0700 dir", dirInfo, err)
	}
	fileInfo, err := os.Stat(DeployAuthMirrorPath(stateDir))
	if err != nil || fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("mirror file stat = %v, %v; want 0600 file", fileInfo, err)
	}
	entries, err := os.ReadDir(HubStateDir(stateDir))
	if err != nil || len(entries) != 1 || entries[0].Name() != "deploy-auth.json" {
		t.Fatalf("HubStateDir entries = %v (%v), want only deploy-auth.json", entries, err)
	}

	got, err := LoadDeployAuthMirror(stateDir)
	if err != nil {
		t.Fatalf("LoadDeployAuthMirror: %v", err)
	}
	want := DeployAuthMirror{
		Schema:      DeployAuthMirrorSchema,
		Connected:   true,
		ObservedAt:  "2026-08-11T12:00:00Z",
		StaleAfter:  "45s",
		HubRepoID:   "org/app",
		GrantID:     "grant-1",
		GrantedBy:   "alice",
		GrantedAt:   "2026-08-11T11:00:00Z",
		ExpiresAt:   "2026-08-11T15:00:00Z",
		Note:        "release window",
		Active:      true,
		Effective:   true,
		Status:      "active",
		EvaluatedAt: "2026-08-11T12:00:00Z",
	}
	if got != want {
		t.Fatalf("LoadDeployAuthMirror =\n%+v\nwant\n%+v", got, want)
	}

	// MarkDeployAuthDisconnected flips connected=false and effective=false while
	// keeping the rest of the mirror metadata intact.
	t1 := t0.Add(30 * time.Second)
	if err := MarkDeployAuthDisconnected(stateDir, t1); err != nil {
		t.Fatalf("MarkDeployAuthDisconnected: %v", err)
	}
	disc, err := LoadDeployAuthMirror(stateDir)
	if err != nil {
		t.Fatalf("LoadDeployAuthMirror(disconnected): %v", err)
	}
	if disc.Connected || disc.Effective {
		t.Errorf("disconnected mirror has connected=%v effective=%v, want both false", disc.Connected, disc.Effective)
	}
	if disc.Schema != DeployAuthMirrorSchema || disc.ObservedAt != "2026-08-11T12:00:30Z" ||
		disc.StaleAfter != "45s" || disc.GrantID != "grant-1" {
		t.Errorf("disconnected mirror = %+v", disc)
	}

	// Atomic update replaces the file cleanly with new state.
	t2 := t1.Add(15 * time.Second)
	state.RevokedBy = "bob"
	state.RevokedAt = "2026-08-11T12:00:40Z"
	state.RevokeNote = "incident"
	state.DeployHold = true
	state.HoldReason = "freeze"
	state.Active = false
	state.Effective = false
	state.Status = "revoked"
	if err := SaveDeployAuthMirror(stateDir, state, "30s", t2); err != nil {
		t.Fatalf("SaveDeployAuthMirror(update): %v", err)
	}
	updated, err := LoadDeployAuthMirror(stateDir)
	if err != nil {
		t.Fatalf("LoadDeployAuthMirror(updated): %v", err)
	}
	if !updated.Connected || !updated.DeployHold || updated.HoldReason != "freeze" ||
		updated.RevokedBy != "bob" || updated.RevokeNote != "incident" || updated.StaleAfter != "30s" {
		t.Errorf("updated mirror = %+v", updated)
	}

	// Invalid JSON and unknown schema are refused.
	if err := os.WriteFile(DeployAuthMirrorPath(stateDir), []byte(`{"schema":"wrong/v0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDeployAuthMirror(stateDir); err == nil || !strings.Contains(err.Error(), "schema") {
		t.Errorf("LoadDeployAuthMirror(wrong schema) = %v, want schema error", err)
	}
	if err := os.WriteFile(DeployAuthMirrorPath(stateDir), []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDeployAuthMirror(stateDir); err == nil {
		t.Error("LoadDeployAuthMirror(corrupt) succeeded, want error")
	}
	// MarkDeployAuthDisconnected recovers a corrupt mirror into a valid disconnected doc.
	if err := MarkDeployAuthDisconnected(stateDir, t2); err != nil {
		t.Fatalf("MarkDeployAuthDisconnected(corrupt): %v", err)
	}
	recovered, err := LoadDeployAuthMirror(stateDir)
	if err != nil || recovered.Connected || recovered.Effective || recovered.Schema != DeployAuthMirrorSchema {
		t.Errorf("recovered mirror = %+v, %v", recovered, err)
	}
}

func TestClientMirrorsDeployAuthStateAndMarksDisconnectedOnStreamDrop(t *testing.T) {
	resp := hubDispatchResponse()
	resp.StaleAfter = "45s"
	hub := newFakeDispatchHub(resp)
	addr := serveFakeHub(t, hub, "")

	stateDir := t.TempDir()
	// Pre-seed a stale connected=true mirror to verify startup resets it before
	// any live DeployAuthState arrives.
	if err := SaveDeployAuthMirror(stateDir, &hubpb.DeployAuthState{
		HubRepoId: "org/app", GrantId: "stale-grant", Active: true, Effective: true, Status: "active",
	}, "30s", time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	runWorkerClient(t, addr, newFakeWorker(), stateDir, &lines{})
	waitFor(t, "worker connected", func() bool {
		k := kinds(hub.messages())
		return len(k) >= 2 && k[0] == "hello" && k[1] == "capacity"
	})

	// Startup mark in loop() ran synchronously before Register/Connect, so the
	// seeded stale mirror must already be marked disconnected before any push.
	startup, err := LoadDeployAuthMirror(stateDir)
	if err != nil {
		t.Fatalf("LoadDeployAuthMirror(after startup): %v", err)
	}
	if startup.Connected || startup.Effective || startup.GrantID != "stale-grant" {
		t.Fatalf("startup mirror = %+v, want Connected=false Effective=false GrantID=stale-grant", startup)
	}

	// Push live DeployAuthState over the Connect stream.
	hub.out <- &hubpb.ConnectResponse{
		Body: &hubpb.ConnectResponse_DeployAuthState{
			DeployAuthState: &hubpb.DeployAuthState{
				HubRepoId:   "org/app",
				GrantId:     "grant-live",
				GrantedBy:   "alice",
				GrantedAt:   "2026-08-11T12:00:00Z",
				NoExpiry:    true,
				Active:      true,
				Effective:   true,
				Status:      "active",
				EvaluatedAt: "2026-08-11T12:01:00Z",
			},
		},
	}
	waitFor(t, "live deploy-auth state mirrored", func() bool {
		m, err := LoadDeployAuthMirror(stateDir)
		return err == nil && m.Connected && m.Effective && m.GrantID == "grant-live" && m.StaleAfter == "45s" && m.NoExpiry
	})

	// Ending the Connect stream while Register keeps succeeding must still mark
	// the mirror disconnected via session()'s deferred mark.
	hub.drop <- struct{}{}
	waitFor(t, "deploy-auth mirror marked disconnected on stream drop", func() bool {
		m, err := LoadDeployAuthMirror(stateDir)
		return err == nil && !m.Connected && !m.Effective && m.GrantID == "grant-live"
	})
}

func TestClientMarksDeployAuthDisconnectedOnStartupAndFailedRegister(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()

	stateDir := t.TempDir()
	if err := SaveDeployAuthMirror(stateDir, &hubpb.DeployAuthState{
		HubRepoId: "org/app", GrantId: "old-grant", Active: true, Effective: true, Status: "active",
	}, "30s", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	warns := &lines{}
	runWorkerClient(t, addr, newFakeWorker(), stateDir, warns)
	waitFor(t, "stale mirror marked disconnected on failed Register", func() bool {
		m, err := LoadDeployAuthMirror(stateDir)
		return err == nil && !m.Connected && !m.Effective
	})
}
