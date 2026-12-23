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
		{"require_approval without a record", DeployAdapterConfig{Command: []string{prog}, RequireApproval: true}, Request{Adapter: "k8s"}, ErrApprovalRequired},
		{"require_approval still pending", DeployAdapterConfig{Command: []string{prog}, RequireApproval: true}, Request{Adapter: "k8s", Approval: ApprovalPending}, ErrApprovalRequired},
		{"require_approval rejected", DeployAdapterConfig{Command: []string{prog}, RequireApproval: true}, Request{Adapter: "k8s", Approval: ApprovalRejected}, ErrApprovalRequired},
		{"dangerous files need approval even when the adapter does not", DeployAdapterConfig{Command: []string{prog}}, Request{Adapter: "k8s", ChangedFiles: []string{"terraform/main.tf"}}, ErrApprovalRequired},
		{"operator blast pattern needs approval", DeployAdapterConfig{Command: []string{prog}, BlastPatterns: []string{"payments/"}}, Request{Adapter: "k8s", ChangedFiles: []string{"payments/api.go"}}, ErrApprovalRequired},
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
