package hubdeploy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// script writes an executable adapter program and returns its path.
func script(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "deploy.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { //nolint:gosec // test script must be executable
		t.Fatal(err)
	}
	return p
}

func executor(cfg DeployAdapterConfig, v VaultMinter) *Executor {
	return &Executor{Adapters: map[string]DeployAdapterConfig{"k8s": cfg}, Vault: v}
}

func TestExecuteRefusesOnHoldOrMissingApprovalWithoutRunning(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	prog := script(t, "touch "+marker)
	tests := []struct {
		name string
		cfg  DeployAdapterConfig
		req  Request
		want error
	}{
		{"deploy_hold", DeployAdapterConfig{Command: []string{prog}}, Request{Adapter: "k8s", DeployHold: true, Approval: ApprovalApproved}, ErrDeployHold},
		{"deploy_hold overrides blanket auth", DeployAdapterConfig{Command: []string{prog}, RequireApproval: true}, Request{Adapter: "k8s", DeployHold: true, BlanketAuth: true, BlanketGrantID: "grant-1"}, ErrDeployHold},
		{"require_approval without a record", DeployAdapterConfig{Command: []string{prog}, RequireApproval: true}, Request{Adapter: "k8s"}, ErrApprovalRequired},
		{"require_approval still pending", DeployAdapterConfig{Command: []string{prog}, RequireApproval: true}, Request{Adapter: "k8s", Approval: ApprovalPending}, ErrApprovalRequired},
		{"require_approval rejected", DeployAdapterConfig{Command: []string{prog}, RequireApproval: true}, Request{Adapter: "k8s", Approval: ApprovalRejected}, ErrApprovalRequired},
		{"dangerous files need approval even when the adapter does not", DeployAdapterConfig{Command: []string{prog}}, Request{Adapter: "k8s", ChangedFiles: []string{"terraform/main.tf"}}, ErrApprovalRequired},
		{"operator blast pattern needs approval", DeployAdapterConfig{Command: []string{prog}, BlastPatterns: []string{"payments/"}}, Request{Adapter: "k8s", ChangedFiles: []string{"payments/api.go"}}, ErrApprovalRequired},
		{"blanket auth on a request naming no bead", DeployAdapterConfig{Command: []string{prog}, RequireApproval: true}, Request{Adapter: "k8s", BlanketAuth: true, BlanketGrantID: "grant-1"}, ErrApprovalRequired},
		{"unknown adapter", DeployAdapterConfig{Command: []string{prog}}, Request{Adapter: "other"}, ErrUnknownAdapter},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := executor(tt.cfg, nil).Execute(context.Background(), tt.req)
			if !errors.Is(err, tt.want) {
				t.Fatalf("Execute err = %v, want %v", err, tt.want)
			}
			if _, statErr := os.Stat(marker); statErr == nil {
				t.Fatal("the adapter ran despite the refusal")
			}
		})
	}
}

func TestExecuteRunsAdapterUnderScrubbedEnvWithVaultToken(t *testing.T) {
	t.Setenv("GH_TOKEN", "ambient-gh-secret")
	t.Setenv("VAULT_TOKEN", "ambient-server-vault-token")
	vault := &FakeVault{Token: "s.minted-secret"}
	prog := script(t, `env; echo "args: $*"; echo "token seen: $VAULT_TOKEN" >&2`)
	cfg := DeployAdapterConfig{
		Command: []string{prog, "--env", "prod; echo injected"}, RequireApproval: true,
		VaultPolicy: "lotan-deploy-homelab", Timeout: time.Minute, Env: map[string]string{"KUBECONFIG": "/etc/k.cfg"},
	}
	res, err := executor(cfg, vault).Execute(context.Background(), Request{
		Adapter: "k8s", HubRepoID: "org/repo", Bead: "lot-9", Approval: ApprovalApproved,
		ChangedFiles: []string{"cmd/main.go"},
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !res.OK() || res.BlastRadius.Dangerous {
		t.Fatalf("result = %+v, want ok and not dangerous", res)
	}
	for _, leak := range []string{"ambient-gh-secret", "ambient-server-vault-token", "s.minted-secret"} {
		if strings.Contains(res.Stdout, leak) || strings.Contains(res.Stderr, leak) {
			t.Errorf("output leaks %q:\nstdout=%s\nstderr=%s", leak, res.Stdout, res.Stderr)
		}
	}
	for _, want := range []string{"VAULT_TOKEN=[redacted]", "VAULT_ADDR=https://vault.example:8200", "VAULT_NAMESPACE=ns", "KUBECONFIG=/etc/k.cfg", "args: --env prod; echo injected"} {
		if !strings.Contains(res.Stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, res.Stdout)
		}
	}
	if strings.Contains(res.Stdout, "\ninjected\n") {
		t.Error("an argument was interpreted by a shell")
	}
	if !strings.Contains(res.Stderr, "token seen: [redacted]") {
		t.Errorf("stderr = %q, want the token scrubbed", res.Stderr)
	}
	minted := vault.Minted()
	if len(minted) != 1 || minted[0].Policy != "lotan-deploy-homelab" || minted[0].DisplayName != "lotan-deploy-k8s-lot-9" || minted[0].TTL <= time.Minute {
		t.Errorf("minted = %+v, want one lotan-deploy-homelab token outliving the adapter timeout", minted)
	}
	if got := vault.Revoked(); len(got) != 1 || got[0] != "acc-lotan-deploy-homelab" {
		t.Errorf("revoked = %v, want the minted accessor revoked after the run", got)
	}
}

func TestExecuteWithoutApprovalRequirementRunsSafeChange(t *testing.T) {
	prog := script(t, "echo deployed")
	res, err := executor(DeployAdapterConfig{Command: []string{prog}}, nil).Execute(context.Background(),
		Request{Adapter: "k8s", ChangedFiles: []string{"internal/x.go"}})
	if err != nil || strings.TrimSpace(res.Stdout) != "deployed" {
		t.Fatalf("Execute = %+v, %v; want deployed", res, err)
	}
}

func TestExecuteBlanketAuthAuthorizesRequireApprovalAndDangerousBlastRadius(t *testing.T) {
	prog := script(t, "echo deployed")
	tests := []struct {
		name          string
		cfg           DeployAdapterConfig
		req           Request
		wantDangerous bool
	}{
		{
			name: "waives require_approval without approval record",
			cfg:  DeployAdapterConfig{Command: []string{prog}, RequireApproval: true},
			req:  Request{Adapter: "k8s", Bead: "lotan-1", BlanketAuth: true, BlanketGrantID: "grant-1"},
		},
		{
			name:          "waives dangerous blast radius with pending approval",
			cfg:           DeployAdapterConfig{Command: []string{prog}},
			req:           Request{Adapter: "k8s", Bead: "lotan-2", Approval: ApprovalPending, BlanketAuth: true, BlanketGrantID: "grant-2", ChangedFiles: []string{"terraform/main.tf"}},
			wantDangerous: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := executor(tt.cfg, nil).Execute(context.Background(), tt.req)
			if err != nil || strings.TrimSpace(res.Stdout) != "deployed" {
				t.Fatalf("Execute = %+v, %v; want deployed", res, err)
			}
			if res.BlastRadius.Dangerous != tt.wantDangerous {
				t.Fatalf("BlastRadius.Dangerous = %v, want %v", res.BlastRadius.Dangerous, tt.wantDangerous)
			}
		})
	}
}

func TestExecuteReportsFailureAndBoundsOutput(t *testing.T) {
	prog := script(t, `i=0; while [ $i -lt 2000 ]; do echo "line-$i-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"; i=$((i+1)); done; echo final-error >&2; exit 3`)
	ex := executor(DeployAdapterConfig{Command: []string{prog}}, nil)
	ex.MaxOutputBytes = 1024
	res, err := ex.Execute(context.Background(), Request{Adapter: "k8s"})
	var failed *FailedError
	if !errors.As(err, &failed) || res.ExitCode != 3 || failed.Result.ExitCode != 3 {
		t.Fatalf("Execute = %+v, %v; want a *FailedError with exit 3", res, err)
	}
	if !res.Truncated || len(res.Stdout) > 1024+len(truncationMarker) || !strings.Contains(res.Stdout, "line-1999-") || strings.Contains(res.Stdout, "line-0-") {
		t.Errorf("stdout not bounded to its tail: %d bytes", len(res.Stdout))
	}
	if !strings.Contains(res.Stderr, "final-error") {
		t.Errorf("stderr = %q", res.Stderr)
	}
}

func TestExecuteKillsAdapterAtTimeout(t *testing.T) {
	prog := script(t, "sleep 30")
	res, err := executor(DeployAdapterConfig{Command: []string{prog}, Timeout: 200 * time.Millisecond}, nil).
		Execute(context.Background(), Request{Adapter: "k8s"})
	var failed *FailedError
	if !errors.As(err, &failed) || !res.TimedOut {
		t.Fatalf("Execute = %+v, %v; want a timed-out *FailedError", res, err)
	}
}

func TestExecuteRefusesUnsafeAdapterConfig(t *testing.T) {
	for name, cmd := range map[string][]string{
		"empty":          nil,
		"relative":       {"deploy.sh"},
		"shell wrapper":  {"/bin/sh", "-c", "kubectl apply -f ."},
		"empty argument": {"/usr/local/bin/x", ""},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := executor(DeployAdapterConfig{Command: cmd}, nil).Execute(context.Background(), Request{Adapter: "k8s"})
			if err == nil {
				t.Fatal("Execute accepted an unsafe adapter")
			}
		})
	}
}

func TestExecuteWithVaultPolicyButNoVaultFails(t *testing.T) {
	prog := script(t, "echo hi")
	_, err := executor(DeployAdapterConfig{Command: []string{prog}, VaultPolicy: "p"}, nil).Execute(context.Background(), Request{Adapter: "k8s"})
	if err == nil {
		t.Fatal("Execute ran an adapter that needs Vault without one")
	}
}

func TestExecuteVerifyCommitRefusesEmptyAndNonDefaultBranch(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	prog := script(t, "touch "+marker)
	const mainSHA = "1111111111111111111111111111111111111111"
	const epicSHA = "2222222222222222222222222222222222222222"

	ex := executor(DeployAdapterConfig{Command: []string{prog}, RequireApproval: true}, nil)
	ex.VerifyCommit = func(_ context.Context, _, commit string) error {
		if commit == epicSHA {
			return ErrCommitNotOnDefaultBranch
		}
		return nil
	}

	for name, sha := range map[string]string{
		"empty commit":  "",
		"branch commit": epicSHA,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ex.Execute(context.Background(), Request{
				Adapter: "k8s", HubRepoID: "org/repo", Approval: ApprovalApproved, DeploySHA: sha,
			})
			if !errors.Is(err, ErrCommitNotOnDefaultBranch) {
				t.Fatalf("Execute err = %v, want ErrCommitNotOnDefaultBranch", err)
			}
			if _, statErr := os.Stat(marker); statErr == nil {
				t.Fatal("adapter ran despite non-default-branch refusal")
			}
		})
	}

	// Default-branch commit with approval succeeds.
	res, err := ex.Execute(context.Background(), Request{
		Adapter: "k8s", HubRepoID: "org/repo", Approval: ApprovalApproved, DeploySHA: mainSHA,
	})
	if err != nil || !res.OK() {
		t.Fatalf("Execute(mainSHA) = %+v, %v; want ok", res, err)
	}
}

func TestValidateVerifyRollbackAndSoak(t *testing.T) {
	prog := script(t, "true")
	base := func(mut func(*DeployAdapterConfig)) DeployAdapterConfig {
		c := DeployAdapterConfig{Command: []string{prog}}
		mut(&c)
		return c
	}
	tests := []struct {
		name    string
		cfg     DeployAdapterConfig
		wantErr bool
	}{
		{"zero-value extras stay valid", base(func(*DeployAdapterConfig) {}), false},
		{"full config", base(func(c *DeployAdapterConfig) {
			c.VerifyCommand, c.RollbackCommand = []string{prog}, []string{prog, "--fast"}
			c.SoakWindow, c.SoakErrorThreshold = time.Hour, 100
		}), false},
		{"relative verify", base(func(c *DeployAdapterConfig) { c.VerifyCommand = []string{"verify.sh"} }), true},
		{"shell rollback", base(func(c *DeployAdapterConfig) { c.RollbackCommand = []string{"/bin/bash", "-c", "x"} }), true},
		{"empty rollback arg", base(func(c *DeployAdapterConfig) { c.RollbackCommand = []string{prog, ""} }), true},
		{"negative verify timeout", base(func(c *DeployAdapterConfig) { c.VerifyTimeout = -1 }), true},
		{"negative rollback timeout", base(func(c *DeployAdapterConfig) { c.RollbackTimeout = -1 }), true},
		{"soak without rollback", base(func(c *DeployAdapterConfig) { c.SoakWindow = time.Minute }), true},
		{"soak too short", base(func(c *DeployAdapterConfig) { c.RollbackCommand, c.SoakWindow = []string{prog}, 29*time.Second }), true},
		{"soak too long", base(func(c *DeployAdapterConfig) { c.RollbackCommand, c.SoakWindow = []string{prog}, 25*time.Hour }), true},
		{"negative threshold", base(func(c *DeployAdapterConfig) { c.SoakErrorThreshold = -1 }), true},
		{"threshold over 100", base(func(c *DeployAdapterConfig) { c.SoakErrorThreshold = 101 }), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.cfg.Validate(); (err != nil) != tt.wantErr {
				t.Fatalf("Validate = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
	got := DeployAdapterConfig{Command: []string{prog}}.WithDefaults()
	if got.VerifyTimeout != 2*time.Minute || got.RollbackTimeout != 5*time.Minute || got.SoakErrorThreshold != 1 {
		t.Errorf("WithDefaults = %+v, want 2m verify, 5m rollback, threshold 1", got)
	}
}

func TestExecuteInjectsDeployContextAndAdapterEnvCannotSpoofIt(t *testing.T) {
	prog := script(t, `echo "sha=$LOTAN_DEPLOY_SHA prev=$LOTAN_PREVIOUS_DEPLOY_SHA bead=$LOTAN_DEPLOY_BEAD repo=$LOTAN_HUB_REPO_ID target=$LOTAN_ROLLBACK_TARGET_SHA failed=${LOTAN_FAILED_DEPLOY_SHA-unset}"`)
	cfg := DeployAdapterConfig{Command: []string{prog}, Env: map[string]string{
		"LOTAN_DEPLOY_SHA": "spoofed", "LOTAN_ROLLBACK_TARGET_SHA": "spoofed", "LOTAN_FAILED_DEPLOY_SHA": "spoofed",
		"LOTAN_PREVIOUS_DEPLOY_SHA": "spoofed", "LOTAN_DEPLOY_BEAD": "spoofed", "LOTAN_HUB_REPO_ID": "spoofed",
	}}
	res, err := executor(cfg, nil).Execute(context.Background(), Request{
		Adapter: "k8s", HubRepoID: "org/repo", Bead: "lot-9", DeploySHA: "bbb", PreviousDeploySHA: "aaa",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if want := "sha=bbb prev=aaa bead=lot-9 repo=org/repo target= failed=unset"; strings.TrimSpace(res.Stdout) != want {
		t.Fatalf("stdout = %q, want %q", res.Stdout, want)
	}
	// A spoofed value whose request field is empty must be absent, not kept.
	res, err = executor(cfg, nil).Execute(context.Background(), Request{Adapter: "k8s", DeploySHA: "bbb"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if want := "sha=bbb prev= bead= repo= target= failed=unset"; strings.TrimSpace(res.Stdout) != want {
		t.Fatalf("stdout with empty fields = %q, want %q", res.Stdout, want)
	}
}

func TestExecuteVerify(t *testing.T) {
	ok := script(t, `echo "verified $LOTAN_DEPLOY_SHA"`)
	bad := script(t, `echo broken >&2; exit 4`)
	req := Request{Adapter: "k8s", DeploySHA: "bbb", DeployHold: true}

	res, err := executor(DeployAdapterConfig{Command: []string{ok}, VerifyCommand: []string{ok}}, nil).ExecuteVerify(context.Background(), req)
	if err != nil || strings.TrimSpace(res.Stdout) != "verified bbb" {
		t.Fatalf("ExecuteVerify = %+v, %v; want verified bbb even under deploy_hold", res, err)
	}

	res, err = executor(DeployAdapterConfig{Command: []string{ok}, VerifyCommand: []string{bad}}, nil).ExecuteVerify(context.Background(), req)
	var failed *FailedError
	if !errors.As(err, &failed) || failed.Phase != "verify" || res.ExitCode != 4 || !strings.Contains(res.Stderr, "broken") {
		t.Fatalf("ExecuteVerify = %+v, %v; want a verify *FailedError with exit 4", res, err)
	}

	if _, err = executor(DeployAdapterConfig{Command: []string{ok}}, nil).ExecuteVerify(context.Background(), req); !errors.Is(err, ErrNoVerifyCommand) {
		t.Fatalf("ExecuteVerify without verify_command err = %v, want ErrNoVerifyCommand", err)
	}
	if _, err = executor(DeployAdapterConfig{Command: []string{ok}}, nil).ExecuteVerify(context.Background(), Request{Adapter: "other"}); !errors.Is(err, ErrUnknownAdapter) {
		t.Fatalf("ExecuteVerify unknown adapter err = %v, want ErrUnknownAdapter", err)
	}
}

func TestExecuteRollbackRestoresTargetThenReverifiesUnderHoldWithVaultToken(t *testing.T) {
	state := filepath.Join(t.TempDir(), "restored")
	rollback := script(t, `echo "$LOTAN_ROLLBACK_TARGET_SHA <- $LOTAN_FAILED_DEPLOY_SHA token=$VAULT_TOKEN"; touch `+state)
	verify := script(t, `echo "verify sha=$LOTAN_DEPLOY_SHA prev=$LOTAN_PREVIOUS_DEPLOY_SHA"; test -f `+state)
	vault := &FakeVault{Token: "s.rollback-secret"}
	cfg := DeployAdapterConfig{
		Command: []string{rollback}, RequireApproval: true, VaultPolicy: "lotan-deploy-homelab",
		RollbackCommand: []string{rollback}, VerifyCommand: []string{verify},
	}
	// The emergency path ignores deploy_hold and approval.
	res, err := executor(cfg, vault).ExecuteRollback(context.Background(), Request{
		Adapter: "k8s", Bead: "lot-9", DeployHold: true, DeploySHA: "bbb", PreviousDeploySHA: "aaa",
	})
	if err != nil {
		t.Fatalf("ExecuteRollback: %v", err)
	}
	if !res.RolledBack || !res.VerifyPassed || res.FailedRollback || res.Verify == nil {
		t.Fatalf("result = %+v, want rolled back and verified", res)
	}
	if got := strings.TrimSpace(res.Rollback.Stdout); got != "aaa <- bbb token=[redacted]" {
		t.Errorf("rollback stdout = %q", got)
	}
	// After the rollback the live commit is the restored target.
	if got := strings.TrimSpace(res.Verify.Stdout); got != "verify sha=aaa prev=bbb" {
		t.Errorf("post-rollback verify stdout = %q, want it to see the rollback target as LOTAN_DEPLOY_SHA", got)
	}
	if minted := vault.Minted(); len(minted) != 2 || minted[0].DisplayName != "lotan-rollback-k8s-lot-9" || minted[1].DisplayName != "lotan-verify-k8s-lot-9" {
		t.Errorf("minted = %+v, want a rollback and a verify token", minted)
	}
	if got := vault.Revoked(); len(got) != 2 {
		t.Errorf("revoked = %v, want both tokens revoked", got)
	}
}

func TestExecuteRollbackReportsFailedRollbackAndRefusesWhenNotRunnable(t *testing.T) {
	ok := script(t, "true")
	bad := script(t, "exit 2")
	req := Request{Adapter: "k8s", DeploySHA: "bbb", PreviousDeploySHA: "aaa"}

	// No verify_command: a clean rollback is complete, but verification is not claimed.
	res, err := executor(DeployAdapterConfig{Command: []string{ok}, RollbackCommand: []string{ok}}, nil).ExecuteRollback(context.Background(), req)
	if err != nil || !res.RolledBack || res.FailedRollback || res.VerifyPassed || res.Verify != nil {
		t.Fatalf("ExecuteRollback = %+v, %v; want rolled back, unverified, not failed", res, err)
	}

	for name, cfg := range map[string]DeployAdapterConfig{
		"rollback command fails":     {Command: []string{ok}, RollbackCommand: []string{bad}, VerifyCommand: []string{ok}},
		"post-rollback verify fails": {Command: []string{ok}, RollbackCommand: []string{ok}, VerifyCommand: []string{bad}},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := executor(cfg, nil).ExecuteRollback(context.Background(), req)
			if err != nil || !res.FailedRollback || res.VerifyPassed {
				t.Fatalf("ExecuteRollback = %+v, %v; want FailedRollback without VerifyPassed", res, err)
			}
			if res.RolledBack == (name == "rollback command fails") {
				t.Errorf("RolledBack = %v", res.RolledBack)
			}
		})
	}

	marker := filepath.Join(t.TempDir(), "ran")
	touch := script(t, "touch "+marker)
	for name, tt := range map[string]struct {
		cfg  DeployAdapterConfig
		req  Request
		want error
	}{
		"no rollback_command": {DeployAdapterConfig{Command: []string{touch}}, req, ErrNoRollbackCommand},
		"no target":           {DeployAdapterConfig{Command: []string{touch}, RollbackCommand: []string{touch}}, Request{Adapter: "k8s", DeploySHA: "bbb"}, ErrNoRollbackTarget},
		"unknown adapter":     {DeployAdapterConfig{Command: []string{touch}, RollbackCommand: []string{touch}}, Request{Adapter: "other", PreviousDeploySHA: "aaa"}, ErrUnknownAdapter},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := executor(tt.cfg, nil).ExecuteRollback(context.Background(), tt.req); !errors.Is(err, tt.want) {
				t.Fatalf("ExecuteRollback err = %v, want %v", err, tt.want)
			}
			if _, statErr := os.Stat(marker); statErr == nil {
				t.Fatal("a command ran despite the refusal")
			}
		})
	}
}

func TestValidatePreflightVault(t *testing.T) {
	prog := script(t, "true")
	tests := []struct {
		name    string
		specs   []VaultPreflightSpec
		wantErr bool
	}{
		{"valid spec", []VaultPreflightSpec{{SecretID: "s1", SeedMode: SeedModeCreateOnly}}, false},
		{"invalid spec", []VaultPreflightSpec{{Mount: "kv"}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DeployAdapterConfig{Command: []string{prog}, PreflightVault: tt.specs}
			if err := cfg.Validate(); (err != nil) != tt.wantErr {
				t.Fatalf("Validate = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestExecutePreflightOrderingAndFailClosed(t *testing.T) {
	t.Run("hold and approval refuse before preflight runs", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		prog := script(t, "touch "+marker)
		vault := &FakeVault{Token: "s.never-minted"}
		pf := &FakeVaultPreflighter{
			Results: []VaultPreflightResult{{SecretID: "s1", Verdict: PreflightVerdictPresent}},
		}
		cfg := DeployAdapterConfig{
			Command:         []string{prog},
			RequireApproval: true,
			VaultPolicy:     "lotan-deploy",
			PreflightVault:  []VaultPreflightSpec{{SecretID: "s1"}},
		}
		ex := &Executor{
			Adapters:       map[string]DeployAdapterConfig{"k8s": cfg},
			Vault:          vault,
			VaultPreflight: pf,
		}
		for _, tc := range []struct {
			name string
			req  Request
			want error
		}{
			{"deploy_hold", Request{Adapter: "k8s", HubRepoID: "org/repo", DeployHold: true, Approval: ApprovalApproved}, ErrDeployHold},
			{"missing approval", Request{Adapter: "k8s", HubRepoID: "org/repo"}, ErrApprovalRequired},
		} {
			if _, err := ex.Execute(context.Background(), tc.req); !errors.Is(err, tc.want) {
				t.Fatalf("%s: err = %v, want %v", tc.name, err, tc.want)
			}
		}
		if got := len(pf.Calls()); got != 0 {
			t.Fatalf("preflight called %d time(s) under hold/unapproved deploy, want 0", got)
		}
		if got := len(vault.Minted()); got != 0 {
			t.Fatalf("vault minted %d token(s), want 0", got)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("adapter ran despite hold/approval refusal")
		}
	})

	t.Run("nil preflighter fails closed without minting or running", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		prog := script(t, "touch "+marker)
		vault := &FakeVault{Token: "s.never-minted"}
		cfg := DeployAdapterConfig{
			Command:        []string{prog},
			VaultPolicy:    "lotan-deploy",
			PreflightVault: []VaultPreflightSpec{{SecretID: "s1"}},
		}
		ex := &Executor{
			Adapters: map[string]DeployAdapterConfig{"k8s": cfg},
			Vault:    vault,
		}
		_, err := ex.Execute(context.Background(), Request{Adapter: "k8s", HubRepoID: "org/repo"})
		if !errors.Is(err, ErrVaultPreflightFailed) {
			t.Fatalf("Execute err = %v, want ErrVaultPreflightFailed", err)
		}
		if got := len(vault.Minted()); got != 0 {
			t.Fatalf("vault minted %d token(s), want 0", got)
		}
		if _, statErr := os.Stat(marker); statErr == nil {
			t.Fatal("adapter ran despite nil VaultPreflight")
		}
	})

	t.Run("non-present verdict or check error fails closed before token mint and command", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			results []VaultPreflightResult
			err     error
		}{
			{
				name: "policy-denied",
				results: []VaultPreflightResult{
					{SecretID: "s1", Verdict: PreflightVerdictPresent},
					{SecretID: "s2", Verdict: "policy-denied", DeniedActor: "reader"},
				},
			},
			{
				name:    "incomplete results",
				results: []VaultPreflightResult{{SecretID: "s1", Verdict: PreflightVerdictPresent}},
			},
			{
				name: "extra results",
				results: []VaultPreflightResult{
					{SecretID: "s1", Verdict: PreflightVerdictPresent},
					{SecretID: "s2", Verdict: PreflightVerdictPresent},
					{SecretID: "s3", Verdict: PreflightVerdictPresent},
				},
			},
			{
				name:    "checker error",
				results: []VaultPreflightResult{{SecretID: "s1", Verdict: "missing"}},
				err:     errors.New("vault 503"),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				marker := filepath.Join(t.TempDir(), "ran")
				prog := script(t, "touch "+marker)
				vault := &FakeVault{Token: "s.never-minted"}
				pf := &FakeVaultPreflighter{Results: tc.results, Err: tc.err}
				cfg := DeployAdapterConfig{
					Command:        []string{prog},
					VaultPolicy:    "lotan-deploy",
					PreflightVault: []VaultPreflightSpec{{SecretID: "s1"}},
				}
				ex := &Executor{
					Adapters:       map[string]DeployAdapterConfig{"k8s": cfg},
					Vault:          vault,
					VaultPreflight: pf,
				}
				res, err := ex.Execute(context.Background(), Request{
					Adapter:        "k8s",
					HubRepoID:      "org/repo",
					ChangedFiles:   []string{"cmd/main.go"},
					PreflightVault: []VaultPreflightSpec{{SecretID: "s2"}},
				})
				var pfErr *VaultPreflightError
				if !errors.Is(err, ErrVaultPreflightFailed) || !errors.As(err, &pfErr) {
					t.Fatalf("Execute err = %v, want *VaultPreflightError wrapping ErrVaultPreflightFailed", err)
				}
				if len(res.Preflight) != len(tc.results) || len(pfErr.Results) != len(tc.results) {
					t.Fatalf("preflight results = res:%d err:%d, want %d", len(res.Preflight), len(pfErr.Results), len(tc.results))
				}
				if got := len(vault.Minted()); got != 0 {
					t.Fatalf("vault minted %d token(s) after preflight failure, want 0", got)
				}
				if _, statErr := os.Stat(marker); statErr == nil {
					t.Fatal("adapter ran despite preflight failure")
				}
			})
		}
	})

	t.Run("all present merges additively and proceeds to mint and run", func(t *testing.T) {
		prog := script(t, "echo deployed")
		vault := &FakeVault{Token: "s.deploy-token"}
		pf := &FakeVaultPreflighter{
			Results: []VaultPreflightResult{
				{SecretID: "s1", Verdict: PreflightVerdictPresent, Seeded: true, PublicKey: "ssh-ed25519 AAAA", Fingerprint: "SHA256:fp1"},
				{SecretID: "s2", Verdict: PreflightVerdictPresent},
			},
		}
		cfg := DeployAdapterConfig{
			Command:        []string{prog},
			VaultPolicy:    "lotan-deploy",
			PreflightVault: []VaultPreflightSpec{{SecretID: "s1", AutoSeedMechanical: true}},
		}
		ex := &Executor{
			Adapters:       map[string]DeployAdapterConfig{"k8s": cfg},
			Vault:          vault,
			VaultPreflight: pf,
		}
		res, err := ex.Execute(context.Background(), Request{
			Adapter:        "k8s",
			HubRepoID:      "org/repo",
			PreflightVault: []VaultPreflightSpec{{SecretID: "s2"}},
		})
		if err != nil || !res.OK() || strings.TrimSpace(res.Stdout) != "deployed" {
			t.Fatalf("Execute = %+v, %v; want deployed", res, err)
		}
		calls := pf.Calls()
		if len(calls) != 1 || calls[0].HubRepoID != "org/repo" || len(calls[0].Specs) != 2 ||
			calls[0].Specs[0].SecretID != "s1" || calls[0].Specs[1].SecretID != "s2" {
			t.Fatalf("preflight calls = %+v, want 1 call with [s1, s2]", calls)
		}
		if len(res.Preflight) != 2 || !res.Preflight[0].Seeded || res.Preflight[0].Fingerprint != "SHA256:fp1" {
			t.Fatalf("res.Preflight = %+v, want seeded preflight results", res.Preflight)
		}
		if len(vault.Minted()) != 1 || len(vault.Revoked()) != 1 {
			t.Fatalf("vault minted=%d revoked=%d, want 1/1", len(vault.Minted()), len(vault.Revoked()))
		}
	})
}

func TestExecutePostPreflightRecheckAuth(t *testing.T) {
	t.Run("deploy_hold flipped during preflight returns ErrDeployHold with zero mints or runs", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		prog := script(t, "touch "+marker)
		vault := &FakeVault{Token: "s.never-minted"}
		held := false
		pf := &FakeVaultPreflighter{
			Fn: func(_ context.Context, _ string, _ []VaultPreflightSpec) ([]VaultPreflightResult, error) {
				held = true
				return []VaultPreflightResult{{SecretID: "s1", Verdict: PreflightVerdictPresent}}, nil
			},
		}
		ex := &Executor{
			Adapters: map[string]DeployAdapterConfig{
				"k8s": {Command: []string{prog}, VaultPolicy: "lotan-deploy", PreflightVault: []VaultPreflightSpec{{SecretID: "s1"}}},
			},
			Vault:          vault,
			VaultPreflight: pf,
		}
		res, err := ex.Execute(context.Background(), Request{
			Adapter: "k8s", HubRepoID: "org/repo", Bead: "b-1", Approval: ApprovalApproved,
			RecheckAuth: func(context.Context) (bool, bool, error) { return held, false, nil },
		})
		if !errors.Is(err, ErrDeployHold) {
			t.Fatalf("Execute err = %v, want ErrDeployHold", err)
		}
		if len(res.Preflight) != 1 {
			t.Fatalf("res.Preflight = %+v, want 1", res.Preflight)
		}
		if got := len(vault.Minted()); got != 0 {
			t.Fatalf("vault minted %d token(s), want 0", got)
		}
		if _, statErr := os.Stat(marker); statErr == nil {
			t.Fatal("adapter ran despite post-preflight deploy_hold")
		}
	})

	t.Run("blanket revoked during preflight returns ErrApprovalRequired with zero mints or runs", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			requireApproval bool
			changedFiles    []string
			blastPatterns   []string
		}{
			{"require_approval adapter", true, []string{"cmd/main.go"}, nil},
			{"dangerous blast radius", false, []string{"infra/prod.tf"}, []string{"infra/**"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				marker := filepath.Join(t.TempDir(), "ran")
				prog := script(t, "touch "+marker)
				vault := &FakeVault{Token: "s.never-minted"}
				blanketLive := true
				pf := &FakeVaultPreflighter{
					Fn: func(_ context.Context, _ string, _ []VaultPreflightSpec) ([]VaultPreflightResult, error) {
						blanketLive = false
						return []VaultPreflightResult{{SecretID: "s1", Verdict: PreflightVerdictPresent}}, nil
					},
				}
				ex := &Executor{
					Adapters: map[string]DeployAdapterConfig{
						"k8s": {
							Command:         []string{prog},
							RequireApproval: tc.requireApproval,
							BlastPatterns:   tc.blastPatterns,
							VaultPolicy:     "lotan-deploy",
							PreflightVault:  []VaultPreflightSpec{{SecretID: "s1"}},
						},
					},
					Vault:          vault,
					VaultPreflight: pf,
				}
				_, err := ex.Execute(context.Background(), Request{
					Adapter: "k8s", HubRepoID: "org/repo", Bead: "b-1",
					ChangedFiles: tc.changedFiles, BlanketAuth: true, BlanketGrantID: "g-1",
					RecheckAuth: func(context.Context) (bool, bool, error) { return false, blanketLive, nil },
				})
				if !errors.Is(err, ErrApprovalRequired) {
					t.Fatalf("Execute err = %v, want ErrApprovalRequired", err)
				}
				if got := len(vault.Minted()); got != 0 {
					t.Fatalf("vault minted %d token(s), want 0", got)
				}
				if _, statErr := os.Stat(marker); statErr == nil {
					t.Fatal("adapter ran despite post-preflight blanket revocation")
				}
			})
		}
	})

	t.Run("recheck error fails closed with zero mints or runs", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		prog := script(t, "touch "+marker)
		vault := &FakeVault{Token: "s.never-minted"}
		pf := &FakeVaultPreflighter{
			Results: []VaultPreflightResult{{SecretID: "s1", Verdict: PreflightVerdictPresent}},
		}
		ex := &Executor{
			Adapters: map[string]DeployAdapterConfig{
				"k8s": {Command: []string{prog}, VaultPolicy: "lotan-deploy", PreflightVault: []VaultPreflightSpec{{SecretID: "s1"}}},
			},
			Vault:          vault,
			VaultPreflight: pf,
		}
		wantErr := errors.New("store read failed")
		_, err := ex.Execute(context.Background(), Request{
			Adapter: "k8s", HubRepoID: "org/repo", Bead: "b-1", Approval: ApprovalApproved,
			RecheckAuth: func(context.Context) (bool, bool, error) { return false, false, wantErr },
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("Execute err = %v, want %v", err, wantErr)
		}
		if got := len(vault.Minted()); got != 0 {
			t.Fatalf("vault minted %d token(s), want 0", got)
		}
		if _, statErr := os.Stat(marker); statErr == nil {
			t.Fatal("adapter ran despite recheck error")
		}
	})

	t.Run("unchanged live blanket grant during preflight mints and runs once", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		prog := script(t, "echo ran >> "+marker)
		vault := &FakeVault{Token: "s.minted-once"}
		pf := &FakeVaultPreflighter{
			Results: []VaultPreflightResult{{SecretID: "s1", Verdict: PreflightVerdictPresent}},
		}
		ex := &Executor{
			Adapters: map[string]DeployAdapterConfig{
				"k8s": {
					Command:         []string{prog},
					RequireApproval: true,
					VaultPolicy:     "lotan-deploy",
					PreflightVault:  []VaultPreflightSpec{{SecretID: "s1"}},
				},
			},
			Vault:          vault,
			VaultPreflight: pf,
		}
		rechecks := 0
		res, err := ex.Execute(context.Background(), Request{
			Adapter: "k8s", HubRepoID: "org/repo", Bead: "b-1",
			BlanketAuth: true, BlanketGrantID: "g-1",
			RecheckAuth: func(context.Context) (bool, bool, error) {
				rechecks++
				return false, true, nil
			},
		})
		if err != nil {
			t.Fatalf("Execute err = %v, want nil", err)
		}
		if rechecks != 1 {
			t.Fatalf("RecheckAuth called %d time(s), want 1", rechecks)
		}
		if len(res.Preflight) != 1 {
			t.Fatalf("res.Preflight = %+v, want 1", res.Preflight)
		}
		if got, rev := len(vault.Minted()), len(vault.Revoked()); got != 1 || rev != 1 {
			t.Fatalf("vault minted=%d revoked=%d, want 1/1", got, rev)
		}
		out, readErr := os.ReadFile(marker)
		if readErr != nil || strings.Count(string(out), "ran") != 1 {
			t.Fatalf("adapter run count = %d (err=%v), want 1", strings.Count(string(out), "ran"), readErr)
		}
	})

	t.Run("recheck cannot grant blanket authority when BlanketAuth is false", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		prog := script(t, "touch "+marker)
		vault := &FakeVault{Token: "s.never-minted"}
		pf := &FakeVaultPreflighter{
			Results: []VaultPreflightResult{{SecretID: "s1", Verdict: PreflightVerdictPresent}},
		}
		ex := &Executor{
			Adapters: map[string]DeployAdapterConfig{
				"k8s": {
					Command:         []string{prog},
					RequireApproval: true,
					VaultPolicy:     "lotan-deploy",
					PreflightVault:  []VaultPreflightSpec{{SecretID: "s1"}},
				},
			},
			Vault:          vault,
			VaultPreflight: pf,
		}
		_, err := ex.Execute(context.Background(), Request{
			Adapter: "k8s", HubRepoID: "org/repo", Bead: "b-1",
			Approval: ApprovalNone, BlanketAuth: false,
			RecheckAuth: func(context.Context) (bool, bool, error) { return false, true, nil },
		})
		if !errors.Is(err, ErrApprovalRequired) {
			t.Fatalf("Execute err = %v, want ErrApprovalRequired", err)
		}
		if got := len(vault.Minted()); got != 0 {
			t.Fatalf("vault minted %d token(s), want 0", got)
		}
		if _, statErr := os.Stat(marker); statErr == nil {
			t.Fatal("adapter ran despite BlanketAuth=false and Approval=none")
		}
	})
}
