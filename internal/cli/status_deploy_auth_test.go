package cli

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/worker"
)

// statusDeployAuthJSON runs `status --json` for the hub-worker repo with the
// host mirror under stateDir and returns its deploy_auth member (nil when
// omitted) and the text status.
func statusDeployAuthJSON(t *testing.T, root, stateDir string) (*struct {
	GrantID    string `json:"grant_id"`
	Active     bool   `json:"active"`
	Effective  bool   `json:"effective"`
	Status     string `json:"status"`
	DeployHold bool   `json:"deploy_hold"`
	HoldReason string `json:"hold_reason"`
}, string) {
	t.Helper()
	base := []string{"--repo", root, "--state-dir", stateDir}
	out := mustRun(t, append(append([]string{}, base...), "--json", "status")...)
	var doc struct {
		DeployAuth *struct {
			GrantID    string `json:"grant_id"`
			Active     bool   `json:"active"`
			Effective  bool   `json:"effective"`
			Status     string `json:"status"`
			DeployHold bool   `json:"deploy_hold"`
			HoldReason string `json:"hold_reason"`
		} `json:"deploy_auth"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	return doc.DeployAuth, mustRun(t, append(base, "status")...)
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#status and drain status surface active deploy authorization
func TestStatusInAHubWorkerRepositoryReadsTheHubMirror(t *testing.T) {
	deployAuthEnv(t, deployAuthT0)
	hub := startFakeDeployAuthHub(t)
	stateDir := t.TempDir()

	// No mirror: nothing to show, and no local journal grant stands in for it.
	if auth, text := statusDeployAuthJSON(t, hub.root, stateDir); auth != nil || strings.Contains(text, "deploy-auth") {
		t.Fatalf("status with no mirror: deploy_auth = %+v, text %q", auth, text)
	}

	saveMirror(t, stateDir, mirrorState(nil), "30s", deployAuthT0)
	auth, text := statusDeployAuthJSON(t, hub.root, stateDir)
	if auth == nil || auth.GrantID != "g1" || !auth.Active || !auth.Effective || auth.Status != "active" {
		t.Fatalf("status deploy_auth = %+v, want the hub grant g1 active and effective", auth)
	}
	if want := "\ndeploy-auth: active, expires 2030-01-02T09:00:00Z [g1] — overnight\n"; !strings.Contains(text, want) {
		t.Fatalf("status text = %q, want it to contain %q", text, want)
	}

	// A hold is surfaced and the grant is not effective.
	saveMirror(t, stateDir, mirrorState(func(s *hubpb.DeployAuthState) { s.DeployHold, s.HoldReason, s.Effective = true, "freeze", false }), "30s", deployAuthT0)
	auth, text = statusDeployAuthJSON(t, hub.root, stateDir)
	if auth == nil || !auth.Active || auth.Effective || !auth.DeployHold || auth.HoldReason != "freeze" {
		t.Fatalf("held deploy_auth = %+v", auth)
	}
	if !strings.Contains(text, "deploy-auth: BLOCKED BY DEPLOY HOLD (freeze)") {
		t.Fatalf("held status text = %q", text)
	}

	// A stale mirror fails closed: the grant is hidden, not reported active.
	saveMirror(t, stateDir, mirrorState(nil), "30s", deployAuthT0.Add(-time.Hour))
	if auth, text := statusDeployAuthJSON(t, hub.root, stateDir); auth != nil || strings.Contains(text, "deploy-auth") {
		t.Fatalf("status with a stale mirror: deploy_auth = %+v, text %q", auth, text)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#status and drain status surface active deploy authorization
func TestStatusInAHubWorkerPaneReadsTheHubMirror(t *testing.T) {
	deployAuthEnv(t, deployAuthT0)
	opts := drainOptions(t, "")
	drainFake(t)
	// The local journal holds a grant of its own; under a hub lease the
	// mirror, which here carries none, is the authority.
	deployAuthDoc(t, opts, "--for", "4h")
	t.Setenv(worker.EnvHubLease, "lease-1")
	saveMirror(t, opts.stateDir, &hubpb.DeployAuthState{HubRepoId: "acme/app", Status: "none"}, "30s", deployAuthT0)
	if _, out, _ := drainRun(opts, "status"); strings.Contains(out, "deploy-auth") {
		t.Fatalf("status under a hub lease surfaced the local grant:\n%s", out)
	}
	saveMirror(t, opts.stateDir, mirrorState(nil), "30s", deployAuthT0)
	if _, out, _ := drainRun(opts, "status"); !strings.Contains(out, "deploy-auth: active, expires 2030-01-02T09:00:00Z [g1]") {
		t.Fatalf("status under a hub lease missed the mirror grant:\n%s", out)
	}
}
