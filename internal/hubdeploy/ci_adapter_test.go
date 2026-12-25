package hubdeploy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/huboidc"
)

func workflowAdapter() DeployAdapterConfig {
	return DeployAdapterConfig{
		Kind: AdapterKindGitHubWorkflow, WorkflowRepo: "tehomio/tevel",
		WorkflowFile: "deploy_tf_homelab.yml", WorkflowTarget: "tf/homelab",
	}
}

func TestValidateGitHubWorkflowAdapter(t *testing.T) {
	with := func(mut func(*DeployAdapterConfig)) DeployAdapterConfig {
		c := workflowAdapter()
		mut(&c)
		return c
	}
	tests := []struct {
		name    string
		cfg     DeployAdapterConfig
		wantErr string
	}{
		{"valid", workflowAdapter(), ""},
		{"valid with ref, lock and never_blanket", with(func(c *DeployAdapterConfig) {
			c.WorkflowRef, c.LockKey, c.NeverBlanket = "release/v1", "tf-homelab", true
		}), ""},
		{"refuses command", with(func(c *DeployAdapterConfig) { c.Command = []string{"/usr/bin/terraform"} }), "command"},
		{"refuses vault_policy", with(func(c *DeployAdapterConfig) { c.VaultPolicy = "tf-homelab" }), "vault_policy"},
		{"needs owner/repo", with(func(c *DeployAdapterConfig) { c.WorkflowRepo = "tevel" }), "workflow_repo"},
		{"refuses traversing repo", with(func(c *DeployAdapterConfig) { c.WorkflowRepo = "tehomio/../x" }), "workflow_repo"},
		{"refuses unsafe workflow file", with(func(c *DeployAdapterConfig) { c.WorkflowFile = "../deploy.yml" }), "workflow_file"},
		{"refuses non-yaml workflow file", with(func(c *DeployAdapterConfig) { c.WorkflowFile = "deploy.sh" }), "workflow_file"},
		{"needs target", with(func(c *DeployAdapterConfig) { c.WorkflowTarget = "" }), "workflow_target"},
		{"refuses bad ref", with(func(c *DeployAdapterConfig) { c.WorkflowRef = "main..x" }), "workflow_ref"},
		{"refuses full ref", with(func(c *DeployAdapterConfig) { c.WorkflowRef = "refs/heads/main" }), "workflow_ref"},
		{"refuses empty ref segment", with(func(c *DeployAdapterConfig) { c.WorkflowRef = "release//v1" }), "workflow_ref"},
		{"refuses dot ref segment", with(func(c *DeployAdapterConfig) { c.WorkflowRef = "release/./v1" }), "workflow_ref"},
		{"refuses option-like repo owner", with(func(c *DeployAdapterConfig) { c.WorkflowRepo = "-x/tevel" }), "workflow_repo"},
		{"refuses invalid lock_key", with(func(c *DeployAdapterConfig) { c.LockKey = "TF Homelab" }), "lock_key"},
		{"refuses unknown kind", with(func(c *DeployAdapterConfig) { c.Kind = "ssh" }), "kind"},
		{"local adapter refuses workflow fields", DeployAdapterConfig{Command: []string{"/bin/true"}, WorkflowRepo: "tehomio/tevel"}, "workflow_repo"},
		{"local adapter refuses invalid lock_key", DeployAdapterConfig{Command: []string{"/bin/true"}, LockKey: "-x"}, "lock_key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate = %v, want an error naming %q", err, tt.wantErr)
			}
		})
	}
}

func TestExecuteNeverBlanketFloorRefusesBlanketAuthButRoutineAdaptersPass(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	prog := script(t, "touch "+marker)
	blanket := Request{Adapter: "k8s", Bead: "lot-1", BlanketAuth: true, BlanketGrantID: "grant-1"}
	tests := []struct {
		name    string
		cfg     DeployAdapterConfig
		req     Request
		wantErr string // empty: the deploy runs
	}{
		{"never_blanket adapter refuses blanket auth", DeployAdapterConfig{Command: []string{prog}, NeverBlanket: true}, blanket, "never_blanket: requires per-run RoleAdmin approval"},
		{"never_unattended bead refuses blanket auth", DeployAdapterConfig{Command: []string{prog}, RequireApproval: true}, func() Request { r := blanket; r.NeverBlanket = true; return r }(), "never_unattended"},
		{"routine require_approval adapter passes under blanket auth", DeployAdapterConfig{Command: []string{prog}, RequireApproval: true}, blanket, ""},
		{"never_blanket adapter passes with a per-run approval", DeployAdapterConfig{Command: []string{prog}, NeverBlanket: true}, Request{Adapter: "k8s", Bead: "lot-1", Approval: ApprovalApproved}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_ = os.Remove(marker)
			_, err := executor(tt.cfg, nil).Execute(context.Background(), tt.req)
			_, statErr := os.Stat(marker)
			if tt.wantErr == "" {
				if err != nil || statErr != nil {
					t.Fatalf("Execute err = %v, ran = %v; want the deploy to run", err, statErr == nil)
				}
				return
			}
			if !errors.Is(err, ErrApprovalRequired) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Execute err = %v, want ErrApprovalRequired citing %q", err, tt.wantErr)
			}
			if statErr == nil {
				t.Fatal("the adapter ran despite the refusal")
			}
		})
	}
}

func TestExecuteRefusesWithErrLockHeldWhileAnotherOwnerHoldsTheLock(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	locks := &FakeLocks{}
	other := LockOwner{Kind: "lease", ID: "lease-7"}
	locks.Hold("tf-homelab", other)
	dispatcher := &FakeDispatcher{}
	wf := workflowAdapter()
	wf.LockKey = "tf-homelab"
	e := &Executor{
		Adapters: map[string]DeployAdapterConfig{
			"local": {Command: []string{script(t, "touch "+marker)}, LockKey: "tf-homelab"},
			"ci":    wf,
		},
		Locks: locks, Workflows: dispatcher,
		RecordJob: func(context.Context, DeployJob) error { return nil },
		VoidJob:   func(context.Context, string) error { return nil },
	}
	for _, adapter := range []string{"local", "ci"} {
		_, err := e.Execute(context.Background(), Request{Adapter: adapter, Approval: ApprovalApproved})
		var held *LockHeldError
		if !errors.Is(err, ErrLockHeld) || !errors.As(err, &held) || held.Holder != other || !strings.Contains(err.Error(), "lease:lease-7") {
			t.Fatalf("%s: Execute err = %v, want ErrLockHeld naming lease:lease-7", adapter, err)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the local adapter ran while the lock was held")
	}
	if got := dispatcher.Calls(); len(got) != 0 {
		t.Errorf("dispatched %+v while the lock was held", got)
	}

	// Once free, a local run takes and releases the lock around itself.
	_ = locks.ReleaseLock(context.Background(), "tf-homelab", other)
	if _, err := e.Execute(context.Background(), Request{Adapter: "local"}); err != nil {
		t.Fatalf("Execute local after release: %v", err)
	}
	if h, ok := locks.Holder("tf-homelab"); ok {
		t.Fatalf("lock still held by %s after the local run", h)
	}
}

func TestExecuteDispatchesGitHubWorkflowAfterRecordingTheJobAndKeepsItsLock(t *testing.T) {
	locks := &FakeLocks{}
	dispatcher := &FakeDispatcher{}
	var recorded []DeployJob
	cfg := workflowAdapter()
	cfg.LockKey = "tf-homelab"
	e := &Executor{
		Adapters: map[string]DeployAdapterConfig{"ci": cfg}, Locks: locks, Workflows: dispatcher,
		RecordJob: func(_ context.Context, job DeployJob) error {
			if len(dispatcher.Calls()) != 0 {
				t.Error("the workflow was dispatched before its job was recorded")
			}
			recorded = append(recorded, job)
			return nil
		},
		VoidJob: func(context.Context, string) error { t.Error("voided a dispatched job"); return nil },
	}
	res, err := e.Execute(context.Background(), Request{Adapter: "ci", HubRepoID: "org/repo", Bead: "lot-1", BlanketAuth: true, DeploySHA: "abc123"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Job == nil || res.OK() {
		t.Fatalf("result = %+v, want a dispatched job that is not yet OK", res)
	}
	calls := dispatcher.Calls()
	if len(recorded) != 1 || len(calls) != 1 {
		t.Fatalf("recorded %d jobs, dispatched %d; want one each", len(recorded), len(calls))
	}
	job, call := recorded[0], calls[0]
	if call.Repo != "tehomio/tevel" || call.Workflow != "deploy_tf_homelab.yml" || call.Ref != DefaultWorkflowRef {
		t.Errorf("dispatch = %+v, want tevel's deploy_tf_homelab.yml on main", call)
	}
	if call.Inputs["job_id"] != job.ID || call.Inputs["target"] != "tf/homelab" || call.Inputs["deploy_sha"] != "abc123" {
		t.Errorf("inputs = %v, want job id, target and deploy sha", call.Inputs)
	}
	if !huboidc.VerifyNonce(call.Inputs["nonce"], job.NonceHash) || strings.Contains(job.NonceHash, call.Inputs["nonce"]) {
		t.Errorf("recorded nonce hash %q does not verify the dispatched nonce, or holds it raw", job.NonceHash)
	}
	if l, ok := locks.Lock("tf-homelab"); !ok || l.Owner != (LockOwner{Kind: LockOwnerDeploy, ID: job.ID}) || l.HubRepoID != "org/repo" {
		t.Errorf("lock = %+v (%v), want the dispatched job, scoped to org/repo, until its result", l, ok)
	}
}

func TestExecuteFailedDispatchVoidsTheJobBeforeReleasingItsLock(t *testing.T) {
	for _, tt := range []struct {
		name     string
		voidErr  error
		wantHeld bool // the lock stays with the job, which the Result carries
	}{
		{"void succeeds: the lock is released", nil, false},
		{"void fails: the job keeps its lock", errors.New("store down"), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			locks := &FakeLocks{}
			cfg := workflowAdapter()
			cfg.LockKey = "tf-homelab"
			var recorded, voided []string
			e := &Executor{
				Adapters: map[string]DeployAdapterConfig{"ci": cfg}, Locks: locks,
				Workflows: &FakeDispatcher{Err: errors.New("github timeout")},
				RecordJob: func(_ context.Context, job DeployJob) error { recorded = append(recorded, job.ID); return nil },
				VoidJob:   func(_ context.Context, id string) error { voided = append(voided, id); return tt.voidErr },
			}
			res, err := e.Execute(context.Background(), Request{Adapter: "ci", Approval: ApprovalApproved})
			if err == nil || len(recorded) != 1 || !strings.Contains(err.Error(), recorded[0]) {
				t.Fatalf("Execute err = %v, want the dispatch failure naming job %v", err, recorded)
			}
			if len(voided) != 1 || voided[0] != recorded[0] {
				t.Fatalf("voided %v, want the recorded job %v", voided, recorded)
			}
			h, held := locks.Holder("tf-homelab")
			if held != tt.wantHeld || (res.Job != nil) != tt.wantHeld {
				t.Fatalf("lock held = %v (%v), result job = %+v; want held and carried = %v", held, h, res.Job, tt.wantHeld)
			}
			if held && h != (LockOwner{Kind: LockOwnerDeploy, ID: recorded[0]}) {
				t.Errorf("lock holder = %v, want job %s", h, recorded[0])
			}
		})
	}
}
