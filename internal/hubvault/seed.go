package hubvault

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"
)

const (
	// SeedModeCreateOnly writes only when no secret exists at the target path (cas=0).
	SeedModeCreateOnly = "create-only"
	// SeedModeAddMissingKeys preserves all existing non-empty keys and writes
	// only missing keys using check-and-set on the observed current version.
	SeedModeAddMissingKeys = "add-missing-keys"
)

var (
	// ErrAlreadyExists is returned when create-only seeding encounters an
	// existing secret at the target KV-v2 path (cas=0 rejected by Vault).
	ErrAlreadyExists = errors.New("hubvault: secret already exists")
	// ErrPartialPairExists is returned when add-missing-keys seeding encounters
	// exactly one half of a paired secret (ssh-ed25519 or password-hash).
	ErrPartialPairExists = errors.New("hubvault: partial keypair or password/hash already exists")
	// ErrSecretDeleted is returned when add-missing-keys seeding encounters a
	// secret whose latest version is soft-deleted or destroyed.
	ErrSecretDeleted = errors.New("hubvault: secret latest version is deleted or destroyed")
	// ErrVaultPolicyDenied is returned when Vault rejects a seed operation with
	// HTTP 403 (for example, seed_policy lacks mount lookup, KV-v2 read, or
	// KV-v2 create/update capability on the target path).
	ErrVaultPolicyDenied = errors.New("hubvault: vault policy denied")
)

// SeedRequest requests server-side mechanical secret generation and KV-v2
// seeding. No field exists for caller-supplied literal secret values.
type SeedRequest struct {
	SecretID string              `json:"secretId,omitempty"`
	Mount    string              `json:"mount,omitempty"`
	Path     string              `json:"path,omitempty"`
	Mode     string              `json:"mode,omitempty"`
	Spec     SecretGeneratorSpec `json:"spec"`
	OpPolicy string              `json:"-"`
	OpTTL    time.Duration       `json:"-"`
}

// SeedResult is the non-secret summary returned by Client.Seed. It carries
// zero private keys, passwords, bcrypt hashes, random values, or UUID values.
type SeedResult struct {
	Mount         string             `json:"mount"`
	Path          string             `json:"path"`
	Mode          string             `json:"mode"`
	Version       int                `json:"version"`
	Noop          bool               `json:"noop"`
	PublicKey     string             `json:"publicKey,omitempty"`
	Fingerprint   string             `json:"fingerprint,omitempty"`
	GeneratedKeys []GeneratedKeyMeta `json:"generatedKeys,omitempty"`
	ExistingKeys  []string           `json:"existingKeys,omitempty"`
	RevokeWarning string             `json:"-"`
}

// ValidateSeedMode validates a seed mode string (empty defaults to create-only).
func ValidateSeedMode(mode string) (string, error) {
	switch mode {
	case "", SeedModeCreateOnly:
		return SeedModeCreateOnly, nil
	case SeedModeAddMissingKeys:
		return SeedModeAddMissingKeys, nil
	default:
		return "", fmt.Errorf("hubvault: unsupported seed mode %q", mode)
	}
}

// Seed generates mechanical secret values server-side and writes them to KV-v2
// under an ephemeral seed_policy token (when configured) using CAS semantics.
func (c *Client) Seed(ctx context.Context, req SeedRequest) (SeedResult, error) {
	mount := req.Mount
	if mount == "" {
		mount = defaultVaultMount
	}
	if err := ValidateVaultMount(mount); err != nil {
		return SeedResult{}, err
	}
	if err := validateSecretPath(req.Path); err != nil {
		return SeedResult{}, err
	}
	mode, err := ValidateSeedMode(req.Mode)
	if err != nil {
		return SeedResult{}, err
	}
	if err := req.Spec.Validate(); err != nil {
		return SeedResult{}, err
	}

	var res SeedResult
	dataURL := "/v1/" + escapeVaultPath(mount) + "/data/" + escapeVaultPath(req.Path)

	revokeWarn, err := c.withOpToken(ctx, req.OpPolicy, "seed", req.OpTTL, func(token string) error {
		if err := c.requireKVv2Mount(ctx, mount, "data/"+req.Path, token); err != nil {
			if errors.Is(err, errMountLookupForbidden) {
				return fmt.Errorf("%w: sys/internal/ui/mounts: HTTP 403", ErrVaultPolicyDenied)
			}
			return err
		}
		switch mode {
		case SeedModeCreateOnly:
			r, err := c.seedCreateOnly(ctx, dataURL, mount, req.Path, mode, req.Spec, 0, ErrAlreadyExists, token)
			if err != nil {
				return err
			}
			res = r
			return nil
		case SeedModeAddMissingKeys:
			r, err := c.seedAddMissingKeys(ctx, dataURL, mount, req.Path, mode, req.Spec, token)
			if err != nil {
				return err
			}
			res = r
			return nil
		default:
			return fmt.Errorf("hubvault: unsupported seed mode %q", mode)
		}
	})
	if err != nil {
		return SeedResult{}, err
	}
	res.RevokeWarning = revokeWarn
	return res, nil
}

func (c *Client) seedCreateOnly(ctx context.Context, dataURL, mount, secretPath, mode string, spec SecretGeneratorSpec, cas int, casErr error, token string) (SeedResult, error) {
	gen, err := Generate(spec)
	if err != nil {
		return SeedResult{}, err
	}
	defer clear(gen.Values)

	dataMap := make(map[string]any, len(gen.Values))
	for k, v := range gen.Values {
		dataMap[k] = v
	}
	defer clear(dataMap)

	ver, err := c.writeKVv2CAS(ctx, dataURL, cas, dataMap, casErr, token)
	if err != nil {
		return SeedResult{}, err
	}
	return SeedResult{
		Mount:         mount,
		Path:          secretPath,
		Mode:          mode,
		Version:       ver,
		Noop:          false,
		PublicKey:     gen.PublicKey,
		Fingerprint:   gen.Fingerprint,
		GeneratedKeys: gen.Keys,
	}, nil
}

func (c *Client) seedAddMissingKeys(ctx context.Context, dataURL, mount, secretPath, mode string, spec SecretGeneratorSpec, token string) (SeedResult, error) {
	status, body, err := c.doLarge(ctx, http.MethodGet, dataURL, nil, token)
	if err != nil {
		return SeedResult{}, err
	}
	switch status {
	case http.StatusNotFound:
		var kv404 struct {
			Data *struct {
				Metadata struct {
					Version      int    `json:"version"`
					Destroyed    bool   `json:"destroyed"`
					DeletionTime string `json:"deletion_time"`
				} `json:"metadata"`
			} `json:"data"`
		}
		if json.Unmarshal(body, &kv404) == nil && kv404.Data != nil && kv404.Data.Metadata.Version > 0 {
			if _, err := isVersionDeleted(kv404.Data.Metadata.Destroyed, kv404.Data.Metadata.DeletionTime, c.now()); err != nil {
				return SeedResult{}, err
			}
			return SeedResult{}, ErrSecretDeleted
		}
		return c.seedCreateOnly(ctx, dataURL, mount, secretPath, mode, spec, 0, ErrCASConflict, token)
	case http.StatusOK:
	case http.StatusForbidden:
		return SeedResult{}, fmt.Errorf("%w: kv/data: HTTP 403", ErrVaultPolicyDenied)
	default:
		return SeedResult{}, statusError("kv/data", status)
	}

	var kv struct {
		Data *struct {
			Data     map[string]json.RawMessage `json:"data"`
			Metadata struct {
				Version      int    `json:"version"`
				Destroyed    bool   `json:"destroyed"`
				DeletionTime string `json:"deletion_time"`
			} `json:"metadata"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &kv) != nil || kv.Data == nil {
		return SeedResult{}, errors.New("hubvault: vault kv data: malformed response")
	}
	defer func() {
		for _, raw := range kv.Data.Data {
			clear(raw)
		}
		clear(kv.Data.Data)
	}()

	currentVersion := kv.Data.Metadata.Version
	if currentVersion <= 0 {
		return SeedResult{}, ErrUnsupportedKVVersion
	}
	deleted, err := isVersionDeleted(kv.Data.Metadata.Destroyed, kv.Data.Metadata.DeletionTime, c.now())
	if err != nil {
		return SeedResult{}, err
	}
	if deleted || kv.Data.Data == nil {
		return SeedResult{}, ErrSecretDeleted
	}

	existing := kv.Data.Data
	existingKeys := make([]string, 0, len(existing))
	for k, raw := range existing {
		if isNonEmptyRawSecretValue(raw) {
			existingKeys = append(existingKeys, k)
		}
	}
	sort.Strings(existingKeys)

	genSpec, noop, err := missingGeneratorSpec(spec, existing)
	if err != nil {
		return SeedResult{}, err
	}
	if noop {
		return SeedResult{
			Mount:        mount,
			Path:         secretPath,
			Mode:         mode,
			Version:      currentVersion,
			Noop:         true,
			ExistingKeys: existingKeys,
		}, nil
	}

	gen, err := Generate(genSpec)
	if err != nil {
		return SeedResult{}, err
	}
	defer clear(gen.Values)

	merged := make(map[string]any, len(existing)+len(gen.Values))
	for k, raw := range existing {
		merged[k] = raw
	}
	for k, v := range gen.Values {
		merged[k] = v
	}
	defer clear(merged)

	ver, err := c.writeKVv2CAS(ctx, dataURL, currentVersion, merged, ErrCASConflict, token)
	if err != nil {
		return SeedResult{}, err
	}
	return SeedResult{
		Mount:         mount,
		Path:          secretPath,
		Mode:          mode,
		Version:       ver,
		Noop:          false,
		PublicKey:     gen.PublicKey,
		Fingerprint:   gen.Fingerprint,
		GeneratedKeys: gen.Keys,
		ExistingKeys:  existingKeys,
	}, nil
}

// isNonEmptyRawSecretValue reports whether a raw JSON value from KV-v2 is
// present and non-empty (neither absent, JSON null, nor empty JSON string).
func isNonEmptyRawSecretValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) != nil {
			return false
		}
		return s != ""
	}
	return true
}

// missingGeneratorSpec determines which subset of spec must be generated given
// existing KV-v2 values, refusing partial pairs for ssh-ed25519 and password-hash.
func missingGeneratorSpec(spec SecretGeneratorSpec, existing map[string]json.RawMessage) (SecretGeneratorSpec, bool, error) {
	if len(spec.Keys) > 0 {
		missing := make(map[string]KeyGeneratorSpec)
		for k, ks := range spec.Keys {
			if !isNonEmptyRawSecretValue(existing[k]) {
				missing[k] = ks
			}
		}
		if len(missing) == 0 {
			return SecretGeneratorSpec{}, true, nil
		}
		return SecretGeneratorSpec{Keys: missing}, false, nil
	}

	switch spec.Generator {
	case GeneratorSSHEd25519:
		privField := defaultIfEmpty(spec.PrivateKeyField, defaultSSHPrivateKeyField)
		pubField := defaultIfEmpty(spec.PublicKeyField, defaultSSHPublicKeyField)
		hasPriv := isNonEmptyRawSecretValue(existing[privField])
		hasPub := isNonEmptyRawSecretValue(existing[pubField])
		if hasPriv && hasPub {
			return SecretGeneratorSpec{}, true, nil
		}
		if hasPriv != hasPub {
			return SecretGeneratorSpec{}, false, ErrPartialPairExists
		}
		return spec, false, nil

	case GeneratorPasswordHash:
		pwField := defaultIfEmpty(spec.PasswordField, defaultPasswordField)
		hashField := defaultIfEmpty(spec.HashField, defaultHashField)
		hasPw := isNonEmptyRawSecretValue(existing[pwField])
		hasHash := isNonEmptyRawSecretValue(existing[hashField])
		if hasPw && hasHash {
			return SecretGeneratorSpec{}, true, nil
		}
		if hasPw != hasHash {
			return SecretGeneratorSpec{}, false, ErrPartialPairExists
		}
		return spec, false, nil

	case GeneratorRandom, GeneratorUUID:
		valField := defaultIfEmpty(spec.ValueField, defaultValueField)
		if isNonEmptyRawSecretValue(existing[valField]) {
			return SecretGeneratorSpec{}, true, nil
		}
		return spec, false, nil

	default:
		return SecretGeneratorSpec{}, false, fmt.Errorf("hubvault: unsupported generator %q", spec.Generator)
	}
}

func (c *Client) writeKVv2CAS(ctx context.Context, dataURL string, cas int, data map[string]any, casErr error, token string) (int, error) {
	payload, err := json.Marshal(map[string]any{
		"options": map[string]int{"cas": cas},
		"data":    data,
	})
	if err != nil {
		return 0, errors.New("hubvault: vault kv write: encoding request failed")
	}
	defer clear(payload)

	status, body, err := c.do(ctx, http.MethodPost, dataURL, payload, token)
	if err != nil {
		return 0, err
	}
	switch status {
	case http.StatusOK:
		var resp struct {
			Data *struct {
				Version int `json:"version"`
			} `json:"data"`
		}
		if json.Unmarshal(body, &resp) != nil || resp.Data == nil {
			return 0, errors.New("hubvault: vault kv write: malformed response")
		}
		return resp.Data.Version, nil
	case http.StatusNoContent:
		return 0, ErrUnsupportedKVVersion
	case http.StatusBadRequest:
		if errorsMention(body, "check-and-set", "did not match") {
			return 0, casErr
		}
		return 0, statusError("kv/write", status)
	case http.StatusForbidden:
		return 0, fmt.Errorf("%w: kv/write: HTTP 403", ErrVaultPolicyDenied)
	default:
		return 0, statusError("kv/write", status)
	}
}
