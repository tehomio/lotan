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

	// Soft-deleted/destroyed latest version returning 404 with metadata.version MUST refuse with ErrSecretDeleted and zero POSTs (P3-1).
	var deletedWrites int
	v.rawHandlers["/v1/kv/data/app/softdeleted"] = func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"data":{"data":null,"metadata":{"version":3,"deletion_time":"2026-12-20T00:00:00Z"}}}`))
			return
		}
		deletedWrites++
		_, _ = w.Write([]byte(`{"data":{"version":4}}`))
	}
	if _, err := c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/softdeleted",
		Mode:  SeedModeAddMissingKeys,
		Spec:  SecretGeneratorSpec{Generator: GeneratorUUID},
	}); !errors.Is(err, ErrSecretDeleted) {
		t.Fatalf("Seed(softdeleted) err = %v, want ErrSecretDeleted", err)
	}
	if deletedWrites != 0 {
		t.Fatalf("Seed(softdeleted) sent %d POST writes, want 0", deletedWrites)
	}
}

func TestClientSeedAddMissingKeysDeletionTimeAndDestroyed(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	v := newFakeVault(t)
	v.now = func() time.Time { return fixedNow }
	c := newClient(t, v, func(cfg *Config) { cfg.Now = func() time.Time { return fixedNow } })

	// 1. Future deletion_time: live secret.
	// add-missing-keys preserves existing human keys and adds only missing keys.
	v.kv["kv/app/future"] = &fakeKVv2Entry{
		version:      2,
		data:         map[string]any{"api_token": "HUMAN-TOKEN-KEEP", "db_password": "EXISTING-DB-PASSWORD"},
		deletionTime: fixedNow.Add(48 * time.Hour).Format(time.RFC3339Nano),
	}
	resFuture, err := c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/future",
		Mode:  SeedModeAddMissingKeys,
		Spec: SecretGeneratorSpec{
			Keys: map[string]KeyGeneratorSpec{
				"db_password": {Generator: GeneratorRandom, Length: 24},
				"added_key":   {Generator: GeneratorUUID},
			},
		},
	})
	if err != nil {
		t.Fatalf("add-missing-keys on future deletion_time: %v", err)
	}
	if resFuture.Noop || resFuture.Version != 3 {
		t.Fatalf("future add-missing-keys result = %+v, want version 3 noop=false", resFuture)
	}
	if v.kv["kv/app/future"].data["api_token"] != "HUMAN-TOKEN-KEEP" ||
		v.kv["kv/app/future"].data["db_password"] != "EXISTING-DB-PASSWORD" ||
		v.kv["kv/app/future"].data["added_key"] == "" {
		t.Fatalf("future add-missing-keys dropped or overwrote existing keys: %+v", v.kv["kv/app/future"].data)
	}

	// 2. Past deletion_time (200 with past deletion_time):
	// add-missing-keys refuses with ErrSecretDeleted and 0 POST writes.
	v.kv["kv/app/past"] = &fakeKVv2Entry{
		version:      4,
		data:         map[string]any{"api_token": "OLD"},
		deletionTime: fixedNow.Add(-time.Minute).Format(time.RFC3339Nano),
	}
	writesBefore := v.writes
	if _, err := c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/past",
		Mode:  SeedModeAddMissingKeys,
		Spec:  SecretGeneratorSpec{Generator: GeneratorUUID},
	}); !errors.Is(err, ErrSecretDeleted) {
		t.Fatalf("add-missing-keys on past deletion_time = %v, want ErrSecretDeleted", err)
	}
	if v.writes != writesBefore {
		t.Fatalf("add-missing-keys on past deletion_time sent %d POST writes, want 0", v.writes-writesBefore)
	}

	// 3. Destroyed version:
	// add-missing-keys refuses with ErrSecretDeleted and 0 POST writes.
	v.kv["kv/app/destroyed"] = &fakeKVv2Entry{
		version:   5,
		destroyed: true,
	}
	writesBefore = v.writes
	if _, err := c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/destroyed",
		Mode:  SeedModeAddMissingKeys,
		Spec:  SecretGeneratorSpec{Generator: GeneratorUUID},
	}); !errors.Is(err, ErrSecretDeleted) {
		t.Fatalf("add-missing-keys on destroyed = %v, want ErrSecretDeleted", err)
	}
	if v.writes != writesBefore {
		t.Fatalf("add-missing-keys on destroyed sent %d POST writes, want 0", v.writes-writesBefore)
	}

	// 4. Unparsable deletion_time (both 200 and 404):
	// add-missing-keys fails closed with zero-echo error and 0 POST writes.
	const canary = "CANARY-BAD-DELETION-TIME"
	v.kv["kv/app/unparsable"] = &fakeKVv2Entry{
		version:      6,
		data:         map[string]any{"k": "v"},
		deletionTime: canary,
	}
	writesBefore = v.writes
	_, err = c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/unparsable",
		Mode:  SeedModeAddMissingKeys,
		Spec:  SecretGeneratorSpec{Generator: GeneratorUUID},
	})
	if err == nil {
		t.Fatal("add-missing-keys on unparsable deletion_time succeeded, want error")
	}
	if strings.Contains(err.Error(), canary) {
		t.Fatalf("add-missing-keys leaked raw deletion_time: %v", err)
	}
	if v.writes != writesBefore {
		t.Fatalf("add-missing-keys on unparsable sent %d POST writes, want 0", v.writes-writesBefore)
	}

	// Unparsable deletion_time in 404 body also fails closed with zero-echo error.
	var unparsable404Writes int
	v.rawHandlers["/v1/kv/data/app/unparsable404"] = func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"data":{"data":null,"metadata":{"version":2,"deletion_time":"` + canary + `"}}}`))
			return
		}
		unparsable404Writes++
	}
	_, err = c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/unparsable404",
		Mode:  SeedModeAddMissingKeys,
		Spec:  SecretGeneratorSpec{Generator: GeneratorUUID},
	})
	if err == nil || errors.Is(err, ErrSecretDeleted) {
		t.Fatalf("404 with unparsable deletion_time err = %v, want parse error", err)
	}
	if strings.Contains(err.Error(), canary) {
		t.Fatalf("404 unparsable deletion_time leaked raw value: %v", err)
	}
	if unparsable404Writes != 0 {
		t.Fatalf("404 unparsable sent %d POST writes, want 0", unparsable404Writes)
	}
}

func TestClientSeedKVv1MountRefusedAndGuards(t *testing.T) {
	ctx := context.Background()
	v := newFakeVault(t)
	v.mountInfo["kv1"] = map[string]any{"path": "kv1/", "type": "kv", "options": nil}
	v.mountsStatus["forbidden"] = http.StatusForbidden
	c := newClient(t, v)

	for _, mode := range []string{SeedModeCreateOnly, SeedModeAddMissingKeys} {
		writesBefore := v.writes
		if _, err := c.Seed(ctx, SeedRequest{
			Mount: "kv1",
			Path:  "app/sec",
			Mode:  mode,
			Spec:  SecretGeneratorSpec{Generator: GeneratorUUID},
		}); !errors.Is(err, ErrUnsupportedKVVersion) {
			t.Fatalf("Seed(kv1, %s) err = %v, want ErrUnsupportedKVVersion", mode, err)
		}
		if v.writes != writesBefore {
			t.Fatalf("Seed(kv1, %s) sent %d POST writes, want 0", mode, v.writes-writesBefore)
		}
	}

	// 403 from mounts endpoint fails closed with ErrVaultPolicyDenied (not ErrUnsupportedKVVersion) and 0 writes.
	writesBefore := v.writes
	_, err := c.Seed(ctx, SeedRequest{
		Mount: "forbidden",
		Path:  "app/sec",
		Mode:  SeedModeCreateOnly,
		Spec:  SecretGeneratorSpec{Generator: GeneratorUUID},
	})
	if err == nil || errors.Is(err, ErrUnsupportedKVVersion) || !errors.Is(err, ErrVaultPolicyDenied) || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("Seed(forbidden mount) err = %v, want ErrVaultPolicyDenied with HTTP 403", err)
	}
	if v.writes != writesBefore {
		t.Fatalf("Seed(forbidden mount) sent %d POST writes, want 0", v.writes-writesBefore)
	}

	// Defense-in-depth: HTTP 204 from writeKVv2CAS maps to ErrUnsupportedKVVersion.
	v.rawHandlers["/v1/kv/data/app/kv1-204"] = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}
	if _, err := c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/kv1-204",
		Mode:  SeedModeCreateOnly,
		Spec:  SecretGeneratorSpec{Generator: GeneratorUUID},
	}); !errors.Is(err, ErrUnsupportedKVVersion) {
		t.Fatalf("Seed(204) err = %v, want ErrUnsupportedKVVersion", err)
	}

	// Defense-in-depth: 200 with metadata.version <= 0 in add-missing-keys maps to ErrUnsupportedKVVersion.
	v.rawHandlers["/v1/kv/data/app/kv1-nover"] = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"data":{"k":"v"},"metadata":{"version":0}}}`))
	}
	if _, err := c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/kv1-nover",
		Mode:  SeedModeAddMissingKeys,
		Spec:  SecretGeneratorSpec{Generator: GeneratorUUID},
	}); !errors.Is(err, ErrUnsupportedKVVersion) {
		t.Fatalf("Seed(version=0) err = %v, want ErrUnsupportedKVVersion", err)
	}
}

func TestClientSeedVault403MapsToPolicyDenied(t *testing.T) {
	ctx := context.Background()
	v := newFakeVault(t)
	c := newClient(t, v)

	// 1. create-only kv/write 403 -> ErrVaultPolicyDenied, nothing written.
	v.rawHandlers["/v1/kv/data/app/deny-write"] = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
	}
	if _, err := c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/deny-write",
		Mode:  SeedModeCreateOnly,
		Spec:  SecretGeneratorSpec{Generator: GeneratorUUID},
	}); !errors.Is(err, ErrVaultPolicyDenied) {
		t.Fatalf("Seed(create-only write 403) err = %v, want ErrVaultPolicyDenied", err)
	}
	if _, exists := v.kv["kv/app/deny-write"]; exists {
		t.Fatal("denied create-only seed wrote secret to Vault")
	}

	// 2. add-missing-keys kv/data GET 403 -> ErrVaultPolicyDenied, 0 POST writes.
	var addGetDenyPosts int
	v.rawHandlers["/v1/kv/data/app/deny-read"] = func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			addGetDenyPosts++
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
	}
	if _, err := c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/deny-read",
		Mode:  SeedModeAddMissingKeys,
		Spec:  SecretGeneratorSpec{Generator: GeneratorUUID},
	}); !errors.Is(err, ErrVaultPolicyDenied) {
		t.Fatalf("Seed(add-missing-keys GET 403) err = %v, want ErrVaultPolicyDenied", err)
	}
	if addGetDenyPosts != 0 {
		t.Fatalf("add-missing-keys GET 403 sent %d POST writes, want 0", addGetDenyPosts)
	}

	// 3. add-missing-keys kv/data GET 200 + POST 403 -> ErrVaultPolicyDenied.
	v.rawHandlers["/v1/kv/data/app/deny-add-write"] = func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"data":{"data":{"existing":"keep"},"metadata":{"version":2}}}`))
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
	}
	if _, err := c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/deny-add-write",
		Mode:  SeedModeAddMissingKeys,
		Spec:  SecretGeneratorSpec{Generator: GeneratorUUID, ValueField: "added"},
	}); !errors.Is(err, ErrVaultPolicyDenied) {
		t.Fatalf("Seed(add-missing-keys POST 403) err = %v, want ErrVaultPolicyDenied", err)
	}

	// 4. Control: HTTP 500 on kv/write does NOT wrap ErrVaultPolicyDenied.
	v.rawHandlers["/v1/kv/data/app/boom-write"] = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"errors":["internal error"]}`))
	}
	_, err := c.Seed(ctx, SeedRequest{
		Mount: "kv",
		Path:  "app/boom-write",
		Mode:  SeedModeCreateOnly,
		Spec:  SecretGeneratorSpec{Generator: GeneratorUUID},
	})
	if err == nil || errors.Is(err, ErrVaultPolicyDenied) || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("Seed(write 500) err = %v, want non-policy-denied HTTP 500 error", err)
	}
}
