package hubdeploy

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestMergePreflightSpecsStrictlyAdditive(t *testing.T) {
	if got := MergePreflightSpecs(nil, nil); got != nil {
		t.Fatalf("MergePreflightSpecs(nil, nil) = %#v, want nil", got)
	}

	decl := []VaultPreflightSpec{
		{
			SecretID:           "jellyfin-rffmpeg-ssh",
			CheckKeys:          true,
			RequiredKeys:       []string{"private_key", "public_key"},
			ReaderPolicy:       "vso-jellyfin",
			AutoSeedMechanical: false,
			SeedMode:           SeedModeCreateOnly,
		},
	}
	req := []VaultPreflightSpec{
		{
			SecretID:           "jellyfin-rffmpeg-ssh",
			AutoSeedMechanical: true,
		},
		{
			Mount:        "kv",
			Path:         "dns/cloudflare",
			RequiredKeys: []string{"api_token"},
		},
	}

	merged := MergePreflightSpecs(decl, req)
	if len(merged) != 3 {
		t.Fatalf("len(merged) = %d, want 3 (declarative kept + request appended)", len(merged))
	}
	if merged[0].SecretID != "jellyfin-rffmpeg-ssh" || merged[0].AutoSeedMechanical || merged[0].ReaderPolicy != "vso-jellyfin" {
		t.Fatalf("declarative entry was altered: %+v", merged[0])
	}
	if merged[1].SecretID != "jellyfin-rffmpeg-ssh" || !merged[1].AutoSeedMechanical {
		t.Fatalf("first request entry = %+v, want appended entry", merged[1])
	}
	if merged[2].Mount != "kv" || merged[2].Path != "dns/cloudflare" {
		t.Fatalf("second request entry = %+v, want kv/dns/cloudflare", merged[2])
	}

	// Mutating caller slices must not mutate merged output.
	decl[0].RequiredKeys[0] = "mutated"
	req[1].RequiredKeys[0] = "mutated"
	if merged[0].RequiredKeys[0] != "private_key" || merged[2].RequiredKeys[0] != "api_token" {
		t.Fatalf("merged RequiredKeys aliased caller slices: %+v, %+v", merged[0].RequiredKeys, merged[2].RequiredKeys)
	}
}

func TestVaultPreflightSpecValidate(t *testing.T) {
	tests := []struct {
		name    string
		spec    VaultPreflightSpec
		wantErr bool
	}{
		{"secret_id only", VaultPreflightSpec{SecretID: "s1"}, false},
		{"path only", VaultPreflightSpec{Path: "app/secret"}, false},
		{"create-only seed_mode", VaultPreflightSpec{SecretID: "s1", SeedMode: SeedModeCreateOnly}, false},
		{"add-missing-keys seed_mode", VaultPreflightSpec{SecretID: "s1", SeedMode: SeedModeAddMissingKeys}, false},
		{"missing both secret_id and path", VaultPreflightSpec{Mount: "kv"}, true},
		{"whitespace secret_id and path", VaultPreflightSpec{SecretID: "  ", Path: "\t"}, true},
		{"invalid seed_mode", VaultPreflightSpec{SecretID: "s1", SeedMode: "overwrite"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.spec.Validate(); (err != nil) != tt.wantErr {
				t.Fatalf("Validate() = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestVaultPreflightErrorWrappingAndJSON(t *testing.T) {
	cause := errors.New("vault unreachable")
	err := &VaultPreflightError{
		Results: []VaultPreflightResult{
			{
				SecretID:      "jellyfin-rffmpeg-ssh",
				Verdict:       "policy-denied",
				Mount:         "kv",
				Path:          "jellyfin/rffmpeg-ssh",
				ReaderChecked: true,
				ReaderExists:  true,
				ReaderAllowed: false,
				DeniedActor:   "reader",
				PublicKey:     "ssh-ed25519 AAAA... lotan",
				Fingerprint:   "SHA256:abc123",
			},
		},
		Cause: cause,
	}
	if !errors.Is(err, ErrVaultPreflightFailed) {
		t.Fatalf("errors.Is(err, ErrVaultPreflightFailed) = false, want true")
	}
	if !errors.Is(err, cause) {
		t.Fatalf("errors.Is(err, cause) = false, want true")
	}
	var target *VaultPreflightError
	if !errors.As(err, &target) || len(target.Results) != 1 {
		t.Fatalf("errors.As failed: target=%+v", target)
	}
	if !strings.Contains(err.Error(), "vault unreachable") {
		t.Fatalf("Error() = %q, want cause included", err.Error())
	}

	verdictErr := &VaultPreflightError{Results: err.Results}
	if !strings.Contains(verdictErr.Error(), "jellyfin-rffmpeg-ssh (policy-denied)") {
		t.Fatalf("verdict Error() = %q, want target and verdict", verdictErr.Error())
	}

	raw, jerr := json.Marshal(err.Results[0])
	if jerr != nil {
		t.Fatalf("json.Marshal: %v", jerr)
	}
	js := string(raw)
	for _, want := range []string{`"secretId":"jellyfin-rffmpeg-ssh"`, `"verdict":"policy-denied"`, `"publicKey":"ssh-ed25519 AAAA... lotan"`, `"fingerprint":"SHA256:abc123"`} {
		if !strings.Contains(js, want) {
			t.Errorf("marshaled result %s missing %s", js, want)
		}
	}
}
