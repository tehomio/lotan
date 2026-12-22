package hubrotate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

// script writes an executable adapter program and returns its path.
func script(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "rotate.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { //nolint:gosec // test script must be executable
		t.Fatal(err)
	}
	return p
}

func kvRule(mod ...func(*RotationRuleConfig)) RotationRuleConfig {
	r := RotationRuleConfig{Backend: BackendKVv2, Adapter: "sync", Mount: "kv", Path: "app/db", Key: "password", AutoRotate: true}
	for _, m := range mod {
		m(&r)
	}
	return r
}

func newExecutor(rule RotationRuleConfig, ad RotationAdapterConfig, v Vault) *Executor {
	return &Executor{
		Adapters: map[string]RotationAdapterConfig{"sync": ad},
		Rules:    map[string]RotationRuleConfig{"r": rule},
		Vault:    v, Now: func() time.Time { return t0 },
	}
}

func TestExecuteRefusesBeforeRunningAnything(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	ad := RotationAdapterConfig{Command: []string{script(t, "touch "+marker)}}
	tests := []struct {
		name   string
		rule   RotationRuleConfig
		req    Request
		want   error
		status Status
	}{
		{"cooldown", kvRule(), Request{Rule: "r", LastRun: t0.Add(-30 * time.Minute)}, ErrRotationCooldown, StatusCooldownBlocked},
		{"explicit cooldown", kvRule(func(r *RotationRuleConfig) { r.Cooldown = 6 * time.Hour }), Request{Rule: "r", LastRun: t0.Add(-2 * time.Hour)}, ErrRotationCooldown, StatusCooldownBlocked},
		{"no approval", kvRule(func(r *RotationRuleConfig) { r.AutoRotate = false }), Request{Rule: "r"}, ErrApprovalRequired, StatusApprovalNeeded},
		{"pending approval", kvRule(func(r *RotationRuleConfig) { r.AutoRotate = false }), Request{Rule: "r", Approval: ApprovalPending}, ErrApprovalRequired, StatusApprovalNeeded},
		{"rejected approval", kvRule(func(r *RotationRuleConfig) { r.AutoRotate = false }), Request{Rule: "r", Approval: ApprovalRejected}, ErrApprovalRequired, StatusRejected},
		{"force never satisfies approval", kvRule(func(r *RotationRuleConfig) { r.AutoRotate = false }), Request{Rule: "r", Force: true, LastRun: t0.Add(-time.Minute)}, ErrApprovalRequired, StatusApprovalNeeded},
		{"unknown rule", kvRule(), Request{Rule: "other"}, ErrUnknownRule, ""},
		{"control characters in context", kvRule(), Request{Rule: "r", FindingID: "f\nLD_PRELOAD=x"}, ErrInvalidRequest, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vault := &FakeVault{Token: "tok"}
			res, err := newExecutor(tt.rule, ad, vault).Execute(context.Background(), tt.req)
			if !errors.Is(err, tt.want) || res.Status != tt.status {
				t.Fatalf("Execute = %+v, %v; want %v with status %q", res, err, tt.want, tt.status)
			}
			if _, statErr := os.Stat(marker); statErr == nil {
				t.Fatal("the adapter ran despite the refusal")
			}
			if calls := vault.Calls(); len(calls) != 0 {
				t.Fatalf("vault was called despite the refusal: %v", calls)
			}
		})
	}
}

func TestCooldownLiftsAfterItsWindowOrWithAdminForce(t *testing.T) {
	ad := RotationAdapterConfig{Command: []string{script(t, "true")}}
	for name, req := range map[string]Request{
		"window elapsed": {Rule: "r", LastRun: t0.Add(-time.Hour)},
		"never ran":      {Rule: "r"},
		"forced":         {Rule: "r", LastRun: t0.Add(-time.Second), Force: true},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := newExecutor(kvRule(), ad, &FakeVault{KVValue: "v"}).Execute(context.Background(), req)
			if err != nil || res.Status != StatusSucceeded {
				t.Fatalf("Execute = %+v, %v; want success", res, err)
			}
		})
	}
	res, err := newExecutor(kvRule(), ad, &FakeVault{}).Execute(context.Background(), Request{Rule: "r", LastRun: t0.Add(-40 * time.Minute)})
	if want := t0.Add(20 * time.Minute); !errors.Is(err, ErrRotationCooldown) || !res.CooldownEndsAt.Equal(want) {
		t.Fatalf("Execute = %+v, %v; want cooldown ending %s", res, err, want)
	}
}

func TestExecuteRunsAdapterUnderScrubbedEnvAndScrubsRotatedSecrets(t *testing.T) {
	t.Setenv("GH_TOKEN", "ambient-gh-secret")
	t.Setenv("VAULT_TOKEN", "ambient-server-vault-token")
	vault := &FakeVault{Token: "s.minted-lease-token", KVValue: "rotated-kv-value-0123456789"}
	prog := script(t, `env; echo "args: $*"; echo "rotated: $LOTAN_ROTATED_SECRET lease: $VAULT_TOKEN" >&2`)
	ad := RotationAdapterConfig{
		Command: []string{prog, "--sync", "a; echo injected"}, VerifyCommand: []string{script(t, `echo "verify sees $LOTAN_ROTATED_SECRET"; [ -n "$VAULT_TOKEN" ]`)},
		VaultPolicy: "lotan-rotate", Timeout: time.Minute, Env: map[string]string{"KUBECONFIG": "/etc/k.cfg", "LOTAN_ROTATION_RULE": "spoofed"},
	}
	res, err := newExecutor(kvRule(), ad, vault).Execute(context.Background(), Request{
		Rule: "r", HubRepoID: "org/repo", Trigger: "secret-leak", FindingID: "f-1",
	})
	if err != nil || !res.OK() || !res.Rotated || res.KVVersion != 7 {
		t.Fatalf("Execute = %+v, %v; want a rotated success at kv version 7", res, err)
	}
	for _, leak := range []string{"ambient-gh-secret", "ambient-server-vault-token", "s.minted-lease-token", "rotated-kv-value-0123456789"} {
		for _, out := range []string{res.Stdout, res.Stderr, res.VerifyStdout, res.VerifyStderr} {
			if strings.Contains(out, leak) {
				t.Errorf("output leaks %q:\n%s", leak, out)
			}
		}
	}
	for _, want := range []string{
		"LOTAN_ROTATION_RULE=r", "LOTAN_HUB_REPO_ID=org/repo", "LOTAN_ROTATION_TRIGGER=secret-leak", "LOTAN_FINDING_ID=f-1",
		"VAULT_TOKEN=[redacted]", "VAULT_ADDR=https://vault.example:8200", "KUBECONFIG=/etc/k.cfg", "args: --sync a; echo injected",
	} {
		if !strings.Contains(res.Stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, res.Stdout)
		}
	}
	if strings.Contains(res.Stdout, "\ninjected\n") || strings.Contains(res.Stdout, "spoofed") {
		t.Error("an argument was shell-interpreted or the adapter overrode the rotation context")
	}
	if !strings.Contains(res.VerifyStdout, "verify sees [redacted]") {
		t.Errorf("verify stdout = %q, want the rotated secret scrubbed", res.VerifyStdout)
	}
	want := []string{"mint:lotan-rotate", "rotate-kv:kv/app/db#password", "revoke-token:acc-lotan-rotate"}
	if got := vault.Calls(); !slices.Equal(got, want) {
		t.Errorf("vault calls = %v, want %v", got, want)
	}
	if m := vault.Minted(); len(m) != 1 || m[0].DisplayName != "lotan-rotate-r-f-1" || m[0].TTL <= 2*time.Minute {
		t.Errorf("minted = %+v, want one token outliving both commands", m)
	}
}

func TestAppRoleOldAccessorIsDestroyedOnlyAfterVerificationPasses(t *testing.T) {
	rule := RotationRuleConfig{Backend: BackendAppRole, Adapter: "sync", Mount: "approle", Role: "ci", AutoRotate: true}
	req := Request{Rule: "r", PreviousAccessor: "old-acc"}

	pass := RotationAdapterConfig{Command: []string{script(t, "true")}, VerifyCommand: []string{script(t, "true")}, VaultPolicy: "p"}
	vault := &FakeVault{Token: "tok", SecretID: "new-secret-id-0123456789"}
	res, err := newExecutor(rule, pass, vault).Execute(context.Background(), req)
	if err != nil || res.NewAccessor != "new-accessor" {
		t.Fatalf("Execute = %+v, %v", res, err)
	}
	want := []string{"mint:p", "rotate-approle:approle/ci", "destroy-accessor:old-acc", "revoke-token:acc-p"}
	if got := vault.Calls(); !slices.Equal(got, want) {
		t.Fatalf("vault calls = %v, want %v", got, want)
	}

	fail := RotationAdapterConfig{Command: []string{script(t, "true")}, VerifyCommand: []string{script(t, "echo login-failed >&2; exit 4")}}
	vault = &FakeVault{SecretID: "new-secret-id-0123456789"}
	res, err = newExecutor(rule, fail, vault).Execute(context.Background(), req)
	var failed *FailedError
	if !errors.As(err, &failed) || failed.Stage != "verify" || res.Status != StatusFailed || res.VerifyPassed == nil || *res.VerifyPassed || res.VerifyExitCode != 4 || !res.Rotated {
		t.Fatalf("Execute = %+v, %v; want a failed verify *FailedError", res, err)
	}
	if got := vault.Calls(); !slices.Equal(got, []string{"rotate-approle:approle/ci"}) {
		t.Fatalf("vault calls = %v, want the old accessor kept after a failed verification", got)
	}
}

func TestVaultFailureStopsBeforeTheCommandAndStillRevokesTheToken(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	ad := RotationAdapterConfig{Command: []string{script(t, "touch "+marker)}, VaultPolicy: "p"}
	vault := &FakeVault{Token: "tok", RotateErr: errors.New("vault kv-write: HTTP 500")}
	res, err := newExecutor(kvRule(), ad, vault).Execute(context.Background(), Request{Rule: "r"})
	var failed *FailedError
	if !errors.As(err, &failed) || failed.Stage != "rotate" || res.Status != StatusFailed || res.Rotated {
		t.Fatalf("Execute = %+v, %v; want a failed, unrotated *FailedError", res, err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("the adapter ran after the Vault rotation failed")
	}
	if got := vault.Calls(); got[len(got)-1] != "revoke-token:acc-p" {
		t.Fatalf("vault calls = %v, want the run token revoked last", got)
	}
}

func TestLeaseRuleRevokesTheLeaseWithoutAnAdapter(t *testing.T) {
	vault := &FakeVault{}
	rule := RotationRuleConfig{Backend: BackendLease, AutoRotate: true}
	ex := &Executor{Rules: map[string]RotationRuleConfig{"r": rule}, Vault: vault}
	if res, err := ex.Execute(context.Background(), Request{Rule: "r", LeaseID: "database/creds/app/abc"}); err != nil || !res.OK() {
		t.Fatalf("Execute = %+v, %v", res, err)
	}
	if got := vault.Calls(); !slices.Equal(got, []string{"revoke-lease:database/creds/app/abc"}) {
		t.Fatalf("vault calls = %v", got)
	}
	if _, err := ex.Execute(context.Background(), Request{Rule: "r", LeaseID: "../sys/x"}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest for a traversal lease id", err)
	}
}

func TestAdapterRuleReportsFailureAndBoundsOutput(t *testing.T) {
	prog := script(t, `i=0; while [ $i -lt 2000 ]; do echo "line-$i-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"; i=$((i+1)); done; echo final-error >&2; exit 3`)
	rule := RotationRuleConfig{Backend: BackendAdapter, Adapter: "sync", AutoRotate: true}
	ex := newExecutor(rule, RotationAdapterConfig{Command: []string{prog}}, nil)
	ex.MaxOutputBytes = 1024
	res, err := ex.Execute(context.Background(), Request{Rule: "r"})
	var failed *FailedError
	if !errors.As(err, &failed) || failed.Stage != "command" || res.ExitCode != 3 || res.Status != StatusFailed || res.Rotated {
		t.Fatalf("Execute = %+v, %v; want a failed command *FailedError with exit 3", res, err)
	}
	if !res.Truncated || len(res.Stdout) > 1024+len(truncationMarker) || !strings.Contains(res.Stdout, "line-1999-") || strings.Contains(res.Stdout, "line-0-") {
		t.Errorf("stdout not bounded to its tail: %d bytes", len(res.Stdout))
	}
}

func TestValidateRefusesUnsafeConfig(t *testing.T) {
	for name, cmd := range map[string][]string{
		"empty": nil, "relative": {"rotate.sh"}, "shell wrapper": {"/bin/sh", "-c", "x"}, "empty argument": {"/usr/local/bin/x", ""},
	} {
		if err := (RotationAdapterConfig{Command: cmd}).Validate(); err == nil {
			t.Errorf("command %s: Validate accepted it", name)
		}
		if err := (RotationAdapterConfig{Command: []string{"/usr/bin/x"}, VerifyCommand: cmd}).Validate(); name != "empty" && err == nil {
			t.Errorf("verify_command %s: Validate accepted it", name)
		}
	}
	for name, rule := range map[string]RotationRuleConfig{
		"cooldown too short":  kvRule(func(r *RotationRuleConfig) { r.Cooldown = time.Minute }),
		"cooldown too long":   kvRule(func(r *RotationRuleConfig) { r.Cooldown = 169 * time.Hour }),
		"unknown backend":     {Backend: "shell"},
		"kv traversal":        kvRule(func(r *RotationRuleConfig) { r.Path = "../sys" }),
		"kv short secret":     kvRule(func(r *RotationRuleConfig) { r.Bytes = 4 }),
		"approle sub-role":    {Backend: BackendAppRole, Mount: "approle", Role: "a/b", Adapter: "sync"},
		"adapter no adapter":  {Backend: BackendAdapter},
		"approle no adapter":  {Backend: BackendAppRole, Mount: "approle", Role: "ci"},
		"negative rotate_int": kvRule(func(r *RotationRuleConfig) { r.RotateInterval = -time.Hour }),
	} {
		if err := rule.Validate(); err == nil {
			t.Errorf("rule %s: Validate accepted it", name)
		}
	}
	ok := RotationAdapterConfig{Command: []string{"/usr/bin/x"}}
	ex := &Executor{
		Adapters: map[string]RotationAdapterConfig{"sync": ok},
		Rules: map[string]RotationRuleConfig{
			"missing-adapter": kvRule(func(r *RotationRuleConfig) { r.Adapter = "nope" }),
			"no-verify":       {Backend: BackendAppRole, Mount: "approle", Role: "ci", Adapter: "sync"},
			"fine":            kvRule(),
		},
	}
	err := ex.Validate()
	if err == nil || !strings.Contains(err.Error(), "missing-adapter") || !strings.Contains(err.Error(), "no-verify") || strings.Contains(err.Error(), "rule fine") {
		t.Fatalf("Executor.Validate = %v, want exactly the two broken rules named", err)
	}
}

func TestExecuteNeedsVaultForVaultNativeRules(t *testing.T) {
	ad := RotationAdapterConfig{Command: []string{script(t, "true")}}
	if _, err := newExecutor(kvRule(), ad, nil).Execute(context.Background(), Request{Rule: "r"}); err == nil {
		t.Fatal("Execute ran a Vault-native rule without a Vault")
	}
}
