package hubvault

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestVaultNameAndPathValidators(t *testing.T) {
	if err := ValidateVaultMount("kv"); err != nil {
		t.Fatalf("ValidateVaultMount(kv): %v", err)
	}
	if err := ValidateVaultMount("team/kv-v2"); err != nil {
		t.Fatalf("ValidateVaultMount(team/kv-v2): %v", err)
	}
	for _, bad := range []string{"", "/kv", "kv/", "kv//a", "kv/../a", "-bad", strings.Repeat("a", 129)} {
		if err := ValidateVaultMount(bad); err == nil {
			t.Errorf("ValidateVaultMount(%q) succeeded, want error", bad)
		}
	}

	if err := ValidateVaultKeyName("private_key"); err != nil {
		t.Fatalf("ValidateVaultKeyName(private_key): %v", err)
	}
	for _, bad := range []string{"", "bad\nkey", "bad\x00key", strings.Repeat("k", 129)} {
		if err := ValidateVaultKeyName(bad); err == nil {
			t.Errorf("ValidateVaultKeyName(%q) succeeded, want error", bad)
		}
	}

	if err := ValidateVaultPrefix("kv/jellyfin/"); err != nil {
		t.Fatalf("ValidateVaultPrefix(kv/jellyfin/): %v", err)
	}
	for _, bad := range []string{"", "/kv/app/", "kv/app", "kv/", "kv/app/*/", "kv/+/"} {
		if err := ValidateVaultPrefix(bad); err == nil {
			t.Errorf("ValidateVaultPrefix(%q) succeeded, want error", bad)
		}
	}
}

func TestClientStatusReportsHealthAndTokenWithoutSecrets(t *testing.T) {
	v := newFakeVault(t)
	v.lookupTTL = 3540
	v.lookupPolicies = []string{"default", "lotan-server"}
	v.lookupExpireTime = "2026-12-25T00:00:00Z"
	c := newClient(t, v)

	st, err := c.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !st.Reachable || !st.Initialized || st.Sealed || st.Version != "1.17.0" ||
		!st.TokenValid || !st.TokenRenewable || st.TokenTTLSecs != 3540 ||
		!slices.Equal(st.TokenPolicies, []string{"default", "lotan-server"}) {
		t.Fatalf("unexpected status: %+v", st)
	}
	rawJSON, _ := json.Marshal(st)
	if strings.Contains(string(rawJSON), fakeServerToken) {
		t.Fatalf("Status JSON leaked server token: %s", rawJSON)
	}

	// Sealed Vault (503) still parses health and reports TokenValid=false.
	v.healthStatus = http.StatusServiceUnavailable
	v.healthBody = map[string]any{"initialized": true, "sealed": true, "version": "1.17.0"}
	badTok := newClient(t, v, func(cfg *Config) { cfg.Token = "wrong" })
	stSealed, err := badTok.Status(context.Background())
	if err != nil {
		t.Fatalf("Status(sealed): %v", err)
	}
	if !stSealed.Reachable || !stSealed.Sealed || stSealed.TokenValid {
		t.Fatalf("sealed status = %+v, want reachable+sealed+tokenInvalid", stSealed)
	}
}

func TestClientProbeEphemeralTokenLifecycleAndFailClosed(t *testing.T) {
	ctx := context.Background()
	v := newFakeVault(t)
	v.allowOpTokens = true
	v.kv["kv/jellyfin/rffmpeg-ssh"] = &fakeKVv2Entry{
		version: 2,
		data: map[string]any{
			"private_key": "SUPER-SECRET-PRIVATE-KEY-MATERIAL",
			"public_key":  "ssh-ed25519 AAAA... lotan",
		},
	}
	v.authRoles["kubernetes/jellyfin"] = map[string]any{
		"token_policies": []string{"vso-jellyfin"},
	}
	v.aclPolicies["vso-jellyfin"] = `path "kv/data/jellyfin/*" { capabilities = ["read"] }`

	c := newClient(t, v)
	res, err := c.Probe(ctx, ProbeRequest{
		Mount:          "kv",
		Path:           "jellyfin/rffmpeg-ssh",
		CheckKeys:      true,
		RequiredKeys:   []string{"private_key", "public_key"},
		ReaderAuthRole: "jellyfin",
		OpPolicy:       "lotan-vault-probe",
		OpTTL:          45 * time.Second,
	})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if res.Verdict != VerdictPresent || !res.SecretExists || res.CurrentVersion != 2 ||
		!res.KeysChecked || !res.KeysOK || !slices.Equal(res.Keys, []string{"private_key", "public_key"}) ||
		!res.ReaderChecked || !res.ReaderExists || !res.ReaderAllowed ||
		!slices.Equal(res.EvaluatedPolicies, []string{"vso-jellyfin"}) {
		t.Fatalf("unexpected present probe result: %+v", res)
	}

	// Verify ephemeral op token was minted with exact metadata and revoked on defer.
	if len(v.minted) != 1 || !v.isRevoked(v.minted[0].accessor) {
		t.Fatalf("expected 1 minted & revoked op token, minted=%v revoked=%v", v.minted, v.revoked)
	}
	if v.createBody["display_name"] != "lotan-op-probe" || v.createBody["ttl"] != "45s" || v.createBody["renewable"] != false {
		t.Fatalf("unexpected token create body: %v", v.createBody)
	}
	meta, _ := v.createBody["meta"].(map[string]any)
	if meta["source"] != "lotan-server" || meta["op"] != "probe" {
		t.Fatalf("unexpected token meta: %v", meta)
	}
	for _, tok := range v.seenOpTokens {
		if tok != v.minted[0].token {
			t.Fatalf("probe called Vault with %q, want ephemeral token %q", tok, v.minted[0].token)
		}
	}

	// Verify zero secret values appear anywhere in the serialized ProbeResult.
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "SUPER-SECRET-PRIVATE-KEY-MATERIAL") ||
		strings.Contains(string(raw), v.minted[0].token) ||
		strings.Contains(string(raw), fakeServerToken) {
		t.Fatalf("ProbeResult leaked secret material: %s", raw)
	}

	// Fail-closed when child token minting returns 403 (must NOT fall back to server token).
	v.seenOpTokens = nil
	v.mintErrStatus = http.StatusForbidden
	if _, err := c.Probe(ctx, ProbeRequest{Mount: "kv", Path: "jellyfin/rffmpeg-ssh", OpPolicy: "lotan-vault-probe"}); !errors.Is(err, ErrOpTokenDenied) || !errors.Is(err, ErrReauth) {
		t.Fatalf("mint 403 err = %v, want ErrOpTokenDenied wrapping ErrReauth", err)
	}
	if len(v.seenOpTokens) != 0 {
		t.Fatalf("mint failure fell back to calling Vault endpoints: %v", v.seenOpTokens)
	}

	// Revoke failure produces non-secret warning without masking result.
	v.mintErrStatus = 0
	v.revokeErrStatus = http.StatusInternalServerError
	resWarn, err := c.Probe(ctx, ProbeRequest{Mount: "kv", Path: "jellyfin/rffmpeg-ssh", OpPolicy: "lotan-vault-probe"})
	if err != nil {
		t.Fatalf("Probe with revoke failure: %v", err)
	}
	if resWarn.RevokeWarning == "" || strings.Contains(resWarn.RevokeWarning, "acc-") || strings.Contains(resWarn.RevokeWarning, "hvs.") {
		t.Fatalf("unexpected revoke warning: %q", resWarn.RevokeWarning)
	}
}

func TestClientProbeVerdictPrecedenceAndEdgeCases(t *testing.T) {
	ctx := context.Background()

	t.Run("probe-token 403 beats everything", func(t *testing.T) {
		v := newFakeVault(t)
		v.denyPaths["/v1/kv/metadata/app/sec"] = true
		c := newClient(t, v)
		res, err := c.Probe(ctx, ProbeRequest{Mount: "kv", Path: "app/sec", ReaderPolicy: "missing-pol"})
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if res.Verdict != VerdictPolicyDenied || res.DeniedActor != "probe-token" {
			t.Fatalf("got (%s, %s), want (policy-denied, probe-token)", res.Verdict, res.DeniedActor)
		}
	})

	t.Run("probe-token metadata 403 after ui/mounts 200", func(t *testing.T) {
		v := newFakeVault(t)
		v.denyMetadataOnly["/v1/kv/metadata/app/sec"] = true
		c := newClient(t, v)
		res, err := c.Probe(ctx, ProbeRequest{Mount: "kv", Path: "app/sec", ReaderPolicy: "missing-pol"})
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if res.Verdict != VerdictPolicyDenied || res.DeniedActor != "probe-token" || res.Detail != "probe token denied metadata read" {
			t.Fatalf("got (%s, %s, %q), want (policy-denied, probe-token, %q)", res.Verdict, res.DeniedActor, res.Detail, "probe token denied metadata read")
		}
	})

	t.Run("reader-missing beats missing secret", func(t *testing.T) {
		v := newFakeVault(t)
		c := newClient(t, v)
		res, err := c.Probe(ctx, ProbeRequest{Mount: "kv", Path: "app/absent", ReaderAuthRole: "absent-role"})
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if res.Verdict != VerdictReaderMissing || res.ReaderExists || res.SecretExists {
			t.Fatalf("got %+v, want reader-missing", res)
		}
	})

	t.Run("reader policy-denied on unparseable HCL and unsupported auth method", func(t *testing.T) {
		v := newFakeVault(t)
		v.aclPolicies["broken"] = `path "kv/data/app/*" { capabilities = ["read"`
		v.authRoles["custom/weird"] = map[string]any{"some_other_field": true}
		c := newClient(t, v)

		res1, err := c.Probe(ctx, ProbeRequest{Mount: "kv", Path: "app/x", ReaderPolicy: "broken"})
		if err != nil {
			t.Fatalf("Probe(broken): %v", err)
		}
		if res1.Verdict != VerdictPolicyDenied || res1.DeniedActor != "reader" || res1.EvalError != "policy_parse_error" {
			t.Fatalf("broken policy = %+v", res1)
		}

		res2, err := c.Probe(ctx, ProbeRequest{Mount: "kv", Path: "app/x", ReaderAuthRole: "weird", ReaderAuthMount: "custom"})
		if err != nil {
			t.Fatalf("Probe(unsupported): %v", err)
		}
		if res2.Verdict != VerdictPolicyDenied || res2.DeniedActor != "reader" || res2.EvalError != "unsupported_auth_method" {
			t.Fatalf("unsupported auth = %+v", res2)
		}

		v.authRoles["kubernetes/badpol"] = map[string]any{"token_policies": []string{"../escape"}}
		res3, err := c.Probe(ctx, ProbeRequest{Mount: "kv", Path: "app/x", ReaderAuthRole: "badpol"})
		if err != nil {
			t.Fatalf("Probe(invalid role policy): %v", err)
		}
		if res3.Verdict != VerdictPolicyDenied || res3.DeniedActor != "reader" || res3.EvalError != "invalid_policy_name" || res3.ReaderAllowed {
			t.Fatalf("invalid role policy = %+v", res3)
		}
	})

	t.Run("missing required key and destroyed metadata report missing", func(t *testing.T) {
		v := newFakeVault(t)
		v.kv["kv/app/partial"] = &fakeKVv2Entry{version: 1, data: map[string]any{"a": "ok", "b": ""}}
		v.kv["kv/app/deleted"] = &fakeKVv2Entry{version: 1, deletionTime: "2020-01-01T00:00:00Z"}
		c := newClient(t, v)

		res1, err := c.Probe(ctx, ProbeRequest{Mount: "kv", Path: "app/partial", RequiredKeys: []string{"a", "b", "c"}})
		if err != nil {
			t.Fatalf("Probe(partial): %v", err)
		}
		if res1.Verdict != VerdictMissing || !res1.SecretExists || res1.KeysOK || !slices.Equal(res1.MissingKeys, []string{"b", "c"}) {
			t.Fatalf("partial keys = %+v", res1)
		}

		res2, err := c.Probe(ctx, ProbeRequest{Mount: "kv", Path: "app/deleted"})
		if err != nil {
			t.Fatalf("Probe(deleted): %v", err)
		}
		if res2.Verdict != VerdictMissing || res2.SecretExists {
			t.Fatalf("deleted secret = %+v", res2)
		}
	})

	t.Run("oversized ACL response fails closed with ErrResponseTooLarge", func(t *testing.T) {
		v := newFakeVault(t)
		v.rawHandlers["/v1/sys/policies/acl/huge"] = func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(strings.Repeat("x", maxReadBodyBytes+10)))
		}
		c := newClient(t, v)
		if _, err := c.Probe(ctx, ProbeRequest{Mount: "kv", Path: "app/x", ReaderPolicy: "huge"}); !errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("oversized policy err = %v, want ErrResponseTooLarge", err)
		}
	})
}

func TestClientProbeDeletionTimeAndDestroyed(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	v := newFakeVault(t)
	v.now = func() time.Time { return fixedNow }
	v.kv["kv/app/future"] = &fakeKVv2Entry{
		version:      1,
		data:         map[string]any{"api_token": "live-token"},
		deletionTime: fixedNow.Add(24 * time.Hour).Format(time.RFC3339Nano),
	}
	v.kv["kv/app/past"] = &fakeKVv2Entry{
		version:      1,
		data:         map[string]any{"api_token": "old-token"},
		deletionTime: fixedNow.Add(-time.Second).Format(time.RFC3339Nano),
	}
	v.kv["kv/app/exact"] = &fakeKVv2Entry{
		version:      1,
		data:         map[string]any{"api_token": "exact-token"},
		deletionTime: fixedNow.Format(time.RFC3339Nano),
	}
	v.kv["kv/app/destroyed"] = &fakeKVv2Entry{
		version:   2,
		destroyed: true,
	}
	const canary = "CANARY-UNPARSABLE-DELETION-TIME-SECRET"
	v.kv["kv/app/unparsable"] = &fakeKVv2Entry{
		version:      1,
		data:         map[string]any{"api_token": "tok"},
		deletionTime: canary,
	}
	c := newClient(t, v, func(cfg *Config) { cfg.Now = func() time.Time { return fixedNow } })

	// Future deletion_time is live.
	resFuture, err := c.Probe(ctx, ProbeRequest{Mount: "kv", Path: "app/future", RequiredKeys: []string{"api_token"}})
	if err != nil {
		t.Fatalf("Probe(future): %v", err)
	}
	if resFuture.Verdict != VerdictPresent || !resFuture.SecretExists || !resFuture.KeysOK {
		t.Fatalf("Probe(future) = %+v, want present + SecretExists + KeysOK", resFuture)
	}

	// Past or exact-now deletion_time is deleted -> missing.
	for _, p := range []string{"app/past", "app/exact", "app/destroyed"} {
		res, err := c.Probe(ctx, ProbeRequest{Mount: "kv", Path: p})
		if err != nil {
			t.Fatalf("Probe(%s): %v", p, err)
		}
		if res.Verdict != VerdictMissing || res.SecretExists {
			t.Fatalf("Probe(%s) = %+v, want missing + SecretExists=false", p, res)
		}
	}

	// Unparsable deletion_time fails closed with zero-echo error.
	if _, err := c.Probe(ctx, ProbeRequest{Mount: "kv", Path: "app/unparsable"}); err == nil {
		t.Fatal("Probe(unparsable) succeeded, want error")
	} else if strings.Contains(err.Error(), canary) {
		t.Fatalf("Probe(unparsable) leaked raw deletion_time: %v", err)
	}
}

func TestClientProbeKVv1MountRefusedAndNon200StatusError(t *testing.T) {
	ctx := context.Background()
	v := newFakeVault(t)
	v.mountInfo["kv1"] = map[string]any{"path": "kv1/", "type": "kv", "options": nil}
	v.mountInfo["kv1opt"] = map[string]any{"path": "kv1opt/", "type": "kv", "options": map[string]string{"version": "1"}}
	v.mountInfo["pki"] = map[string]any{"path": "pki/", "type": "pki", "options": nil}
	v.mountInfo["mismatch"] = map[string]any{"path": "other/", "type": "kv", "options": map[string]string{"version": "2"}}
	v.mountsStatus["forbidden"] = http.StatusForbidden
	v.mountsStatus["boom"] = http.StatusInternalServerError
	c := newClient(t, v)

	for _, mount := range []string{"kv1", "kv1opt", "pki", "mismatch"} {
		if _, err := c.Probe(ctx, ProbeRequest{Mount: mount, Path: "app/sec"}); !errors.Is(err, ErrUnsupportedKVVersion) {
			t.Fatalf("Probe(mount=%s) err = %v, want ErrUnsupportedKVVersion", mount, err)
		}
	}

	// 403 on sys/internal/ui/mounts maps to policy-denied/probe-token (mirroring
	// real Vault when probe_policy grants no capability on the target mount/path).
	res, err := c.Probe(ctx, ProbeRequest{Mount: "forbidden", Path: "app/sec"})
	if err != nil {
		t.Fatalf("Probe(mount=forbidden) err = %v, want policy-denied verdict", err)
	}
	if res.Verdict != VerdictPolicyDenied || res.DeniedActor != "probe-token" {
		t.Fatalf("Probe(mount=forbidden) = (%s, %s), want (policy-denied, probe-token)", res.Verdict, res.DeniedActor)
	}

	// Other non-200 statuses (e.g. 500) still fail closed with statusError.
	_, err = c.Probe(ctx, ProbeRequest{Mount: "boom", Path: "app/sec"})
	if err == nil {
		t.Fatal("Probe(mount=boom) succeeded, want status error")
	}
	if errors.Is(err, ErrUnsupportedKVVersion) {
		t.Fatalf("Probe(mount=boom) returned ErrUnsupportedKVVersion, want status error: %v", err)
	}
	if !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("Probe(mount=boom) err = %v, want %q", err, "HTTP 500")
	}
}

func TestClientProbeMixedCaseReaderPolicy(t *testing.T) {
	ctx := context.Background()
	v := newFakeVault(t)
	v.kv["kv/app/sec"] = &fakeKVv2Entry{
		version: 1,
		data:    map[string]any{"token": "secret-val"},
	}
	// Vault lowercases policy names in both auth roles and sys/policies/acl.
	v.authRoles["kubernetes/app-role"] = map[string]any{
		"token_policies": []string{"app-reader"},
	}
	v.aclPolicies["app-reader"] = `path "kv/data/app/sec" { capabilities = ["read"] }`
	v.authRoles["kubernetes/missing-pol-role"] = map[string]any{
		"token_policies": []string{"app-reader", "missing-policy"},
	}

	c := newClient(t, v)

	// Role binding + mixed-case reader_policy matches Vault's lowercased token_policies.
	resRole, err := c.Probe(ctx, ProbeRequest{
		Mount:          "kv",
		Path:           "app/sec",
		RequiredKeys:   []string{"token"},
		ReaderAuthRole: "app-role",
		ReaderPolicy:   "App-Reader",
	})
	if err != nil {
		t.Fatalf("Probe(role + mixed-case policy): %v", err)
	}
	if resRole.Verdict != VerdictPresent || !resRole.ReaderExists || !resRole.ReaderAllowed ||
		!slices.Equal(resRole.EvaluatedPolicies, []string{"app-reader"}) {
		t.Fatalf("Probe(role + mixed-case policy) = %+v, want present with evaluatedPolicies=[app-reader]", resRole)
	}

	// Direct mixed-case reader_policy (no auth role) fetches Vault's lowercased ACL policy.
	resDirect, err := c.Probe(ctx, ProbeRequest{
		Mount:        "kv",
		Path:         "app/sec",
		RequiredKeys: []string{"token"},
		ReaderPolicy: "App-Reader",
	})
	if err != nil {
		t.Fatalf("Probe(direct mixed-case policy): %v", err)
	}
	if resDirect.Verdict != VerdictPresent || !resDirect.ReaderExists || !resDirect.ReaderAllowed ||
		!slices.Equal(resDirect.EvaluatedPolicies, []string{"app-reader"}) {
		t.Fatalf("Probe(direct mixed-case policy) = %+v, want present with evaluatedPolicies=[app-reader]", resDirect)
	}

	// Missing policy with mixed-case reader_policy matches MissingPolicies case-insensitively.
	resMissing, err := c.Probe(ctx, ProbeRequest{
		Mount:          "kv",
		Path:           "app/sec",
		ReaderAuthRole: "missing-pol-role",
		ReaderPolicy:   "Missing-Policy",
	})
	if err != nil {
		t.Fatalf("Probe(missing mixed-case policy): %v", err)
	}
	if resMissing.Verdict != VerdictReaderMissing || resMissing.ReaderExists ||
		!slices.Equal(resMissing.MissingPolicies, []string{"missing-policy"}) {
		t.Fatalf("Probe(missing mixed-case policy) = %+v, want reader-missing with missingPolicies=[missing-policy]", resMissing)
	}
}
