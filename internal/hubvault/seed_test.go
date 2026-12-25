package hubvault

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestClientSeedCreateOnlyAndZeroSecretEcho(t *testing.T) {
	ctx := context.Background()
	v := newFakeVault(t)
	v.allowOpTokens = true
	c := newClient(t, v)

	req := SeedRequest{
		Mount:    "kv",
		Path:     "jellyfin/rffmpeg-ssh",
		Spec:     SecretGeneratorSpec{Generator: GeneratorSSHEd25519, Comment: "lotan-test"},
		OpPolicy: "lotan-vault-seed",
		OpTTL:    30 * time.Second,
	}

	res, err := c.Seed(ctx, req)
	if err != nil {
		t.Fatalf("Seed(create-only): %v", err)
	}
	if res.Version != 1 || res.Noop || res.Mode != SeedModeCreateOnly ||
		!strings.HasPrefix(res.PublicKey, "ssh-ed25519 ") || !strings.HasPrefix(res.Fingerprint, "SHA256:") {
		t.Fatalf("unexpected seed result: %+v", res)
	}

	// Verify ephemeral seed token minted & revoked.
	if len(v.minted) != 1 || !v.isRevoked(v.minted[0].accessor) {
		t.Fatalf("expected 1 minted & revoked seed token, minted=%v revoked=%v", v.minted, v.revoked)
	}
	if v.createBody["display_name"] != "lotan-op-seed" {
		t.Fatalf("display_name = %v, want lotan-op-seed", v.createBody["display_name"])
	}

	// Verify private key was written to Vault but NEVER appears in SeedResult JSON.
	stored := v.kv["kv/jellyfin/rffmpeg-ssh"]
	if stored == nil {
		t.Fatal("secret not written to fakeVault")
	}
	privKey, _ := stored.data["private_key"].(string)
	if !strings.Contains(privKey, "BEGIN OPENSSH PRIVATE KEY") {
		t.Fatalf("stored private_key missing PEM header")
	}
	rawJSON, _ := json.Marshal(res)
	if strings.Contains(string(rawJSON), privKey) || strings.Contains(string(rawJSON), "BEGIN OPENSSH PRIVATE KEY") {
		t.Fatalf("SeedResult leaked private key: %s", rawJSON)
	}

	// Second create-only fails with ErrAlreadyExists and does not overwrite.
	if _, err := c.Seed(ctx, req); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("second create-only err = %v, want ErrAlreadyExists", err)
	}
	if v.kv["kv/jellyfin/rffmpeg-ssh"].data["private_key"] != privKey {
		t.Fatal("second create-only overwrote existing private_key")
	}

	// Fail-closed when seed_policy minting fails.
	v.mintErrStatus = http.StatusForbidden
	if _, err := c.Seed(ctx, SeedRequest{
		Mount:    "kv",
		Path:     "jellyfin/never-created",
		Spec:     SecretGeneratorSpec{Generator: GeneratorUUID},
		OpPolicy: "lotan-vault-seed",
	}); !errors.Is(err, ErrOpTokenDenied) || !errors.Is(err, ErrReauth) {
		t.Fatalf("mint 403 err = %v, want ErrOpTokenDenied wrapping ErrReauth", err)
	}
	if _, exists := v.kv["kv/jellyfin/never-created"]; exists {
		t.Fatal("mint failure still wrote secret to Vault")
	}
}

func TestClientSeedAddMissingKeysPreservesExistingAndGuardsPairs(t *testing.T) {
	ctx := context.Background()
	v := newFakeVault(t)
	v.kv["kv/app/multi"] = &fakeKVv2Entry{
		version: 3,
		data:    map[string]any{"existing_key": "KEEP-ME-INTACT"},
	}
	c := newClient(t, v)

	multiSpec := SecretGeneratorSpec{
		Keys: map[string]KeyGeneratorSpec{
			"existing_key": {Generator: GeneratorRandom, Length: 24},
			"added_uuid":   {Generator: GeneratorUUID},
		},
	}

	res, err := c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/multi",
		Mode:  SeedModeAddMissingKeys,
		Spec:  multiSpec,
	})
	if err != nil {
		t.Fatalf("Seed(add-missing-keys): %v", err)
	}
	if res.Noop || res.Version != 4 || !slices.Equal(res.ExistingKeys, []string{"existing_key"}) ||
		len(res.GeneratedKeys) != 1 || res.GeneratedKeys[0].Key != "added_uuid" {
		t.Fatalf("unexpected add-missing-keys result: %+v", res)
	}
	if v.kv["kv/app/multi"].data["existing_key"] != "KEEP-ME-INTACT" {
		t.Fatalf("existing_key was overwritten: %v", v.kv["kv/app/multi"].data["existing_key"])
	}
	addedVal, _ := v.kv["kv/app/multi"].data["added_uuid"].(string)
	if len(addedVal) != 36 {
		t.Fatalf("added_uuid = %q, want 36-char UUID", addedVal)
	}
	rawJSON, _ := json.Marshal(res)
	if strings.Contains(string(rawJSON), "KEEP-ME-INTACT") || strings.Contains(string(rawJSON), addedVal) {
		t.Fatalf("SeedResult leaked secret values: %s", rawJSON)
	}

	// Calling add-missing-keys again is a no-op with no version bump.
	noopRes, err := c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/multi",
		Mode:  SeedModeAddMissingKeys,
		Spec:  multiSpec,
	})
	if err != nil {
		t.Fatalf("Seed(noop): %v", err)
	}
	if !noopRes.Noop || noopRes.Version != 4 || v.kv["kv/app/multi"].version != 4 {
		t.Fatalf("expected noop at version 4, got %+v", noopRes)
	}

	// Partial pair on ssh-ed25519 or password-hash fails closed with ErrPartialPairExists.
	v.kv["kv/app/partial-ssh"] = &fakeKVv2Entry{version: 1, data: map[string]any{"public_key": "ssh-ed25519 AAAA..."}}
	if _, err := c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/partial-ssh",
		Mode:  SeedModeAddMissingKeys,
		Spec:  SecretGeneratorSpec{Generator: GeneratorSSHEd25519},
	}); !errors.Is(err, ErrPartialPairExists) {
		t.Fatalf("partial ssh pair err = %v, want ErrPartialPairExists", err)
	}

	v.kv["kv/app/partial-pw"] = &fakeKVv2Entry{version: 1, data: map[string]any{"password": "already-set"}}
	if _, err := c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/partial-pw",
		Mode:  SeedModeAddMissingKeys,
		Spec:  SecretGeneratorSpec{Generator: GeneratorPasswordHash},
	}); !errors.Is(err, ErrPartialPairExists) {
		t.Fatalf("partial password-hash pair err = %v, want ErrPartialPairExists", err)
	}

	// CAS conflict during concurrent write returns ErrCASConflict.
	v.kv["kv/app/race"] = &fakeKVv2Entry{version: 2, data: map[string]any{"other": "1"}}
	v.casFailOnce = true
	if _, err := c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/race",
		Mode:  SeedModeAddMissingKeys,
		Spec:  SecretGeneratorSpec{Generator: GeneratorUUID},
	}); !errors.Is(err, ErrCASConflict) {
		t.Fatalf("CAS conflict err = %v, want ErrCASConflict", err)
	}

	// Byte-identical preservation of existing JSON values (e.g. >53-bit integer).
	var postedBody string
	v.rawHandlers["/v1/kv/data/app/rawjson"] = func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"data":{"data":{"big_id":9007199254740993},"metadata":{"version":5}}}`))
			return
		}
		b, _ := io.ReadAll(r.Body)
		postedBody = string(b)
		_, _ = w.Write([]byte(`{"data":{"version":6}}`))
	}
	rawRes, err := c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/rawjson",
		Mode:  SeedModeAddMissingKeys,
		Spec:  SecretGeneratorSpec{Generator: GeneratorUUID, ValueField: "added"},
	})
	if err != nil {
		t.Fatalf("Seed(rawjson): %v", err)
	}
	if rawRes.Version != 6 || !strings.Contains(postedBody, `"big_id":9007199254740993`) {
		t.Fatalf("existing JSON value was not preserved byte-identically: ver=%d body=%s", rawRes.Version, postedBody)
	}

	// Soft-deleted/destroyed latest version returning 404 with metadata.version uses that version as CAS.
	var deletedCAS int
	v.rawHandlers["/v1/kv/data/app/softdeleted"] = func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"data":{"data":null,"metadata":{"version":3,"deletion_time":"2026-12-20T00:00:00Z"}}}`))
			return
		}
		var body struct {
			Options struct {
				CAS int `json:"cas"`
			} `json:"options"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		deletedCAS = body.Options.CAS
		if deletedCAS != 3 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errors":["check-and-set parameter did not match the current version"]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"version":4}}`))
	}
	delRes, err := c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/softdeleted",
		Mode:  SeedModeAddMissingKeys,
		Spec:  SecretGeneratorSpec{Generator: GeneratorUUID},
	})
	if err != nil {
		t.Fatalf("Seed(softdeleted): %v", err)
	}
	if delRes.Version != 4 || deletedCAS != 3 {
		t.Fatalf("softdeleted seed = (ver=%d, cas=%d), want (4, 3)", delRes.Version, deletedCAS)
	}
}
