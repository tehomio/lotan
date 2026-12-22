package hubvault

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode"
)

// Rotation primitives. They run as the server's own Vault token over the same
// Client.do transport as the token broker (no vault binary, TLS verified, no
// redirects), and, like it, never put secret bytes or Vault response bodies in
// an error: a failure names the operation and the HTTP status only. A freshly
// generated secret is handed back once to the caller (the rotation executor,
// internal/hubrotate), which scrubs it from anything it reports.

const (
	// MinSecretBytes and MaxSecretBytes bound the random length of a value
	// RotateKVv2Secret generates.
	MinSecretBytes = 16
	MaxSecretBytes = 64
	// DefaultSecretBytes is used when KVv2Rotation.Bytes is zero.
	DefaultSecretBytes = 32

	// SecretEncodingBase64URL and SecretEncodingHex name how generated random
	// bytes are written. The zero value of KVv2Rotation.Encoding is base64url.
	SecretEncodingBase64URL = "base64url"
	SecretEncodingHex       = "hex"

	// maxCASAttempts bounds the read-modify-write loop when concurrent
	// writers keep moving the KV version.
	maxCASAttempts = 3
)

// ErrCASConflict means a KV v2 secret kept changing under RotateKVv2Secret, so
// no write landed. Nothing was rotated; retrying later is safe.
var ErrCASConflict = errors.New("hubvault: kv v2 secret changed concurrently")

// ValidateVaultPath refuses a Vault mount, path, role or lease id that could
// change what an API URL addresses: empty, a leading or trailing "/", an
// empty segment, "..", "%" (no percent-encoding tricks), "\", "?" or "#",
// whitespace and control characters. Callers build URLs by concatenation only
// after this passes.
func ValidateVaultPath(p string) error {
	if p == "" {
		return errors.New("hubvault: vault path is empty")
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return errors.New("hubvault: vault path must not start or end with '/'")
	}
	if strings.Contains(p, "//") {
		return errors.New("hubvault: vault path has an empty segment")
	}
	if strings.Contains(p, "..") {
		return errors.New("hubvault: vault path must not contain '..'")
	}
	if slices.Contains(strings.Split(p, "/"), ".") {
		return errors.New("hubvault: vault path must not contain a '.' segment")
	}
	for _, r := range p {
		switch {
		case r == '%' || r == '?' || r == '#' || r == '\\':
			return fmt.Errorf("hubvault: vault path must not contain %q", r)
		case unicode.IsSpace(r) || unicode.IsControl(r):
			return errors.New("hubvault: vault path must not contain whitespace or control characters")
		}
	}
	return nil
}

// validateSegment is ValidateVaultPath for a single path element (a role).
func validateSegment(what, s string) error {
	if err := ValidateVaultPath(s); err != nil || strings.Contains(s, "/") {
		return fmt.Errorf("hubvault: invalid vault %s", what)
	}
	return nil
}

// call sends one authenticated request as the server's token. A 403 is
// ErrReauth.
func (c *Client) call(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	token, err := c.serverToken()
	if err != nil {
		return 0, nil, err
	}
	status, resp, err := c.do(ctx, method, path, body, token)
	if err != nil {
		return 0, nil, err
	}
	if status == http.StatusForbidden {
		return status, nil, ErrReauth
	}
	return status, resp, nil
}

// RevokeLeaseID revokes the Vault lease leaseID and everything it spawned. A
// lease Vault no longer knows counts as revoked, so it is idempotent.
func (c *Client) RevokeLeaseID(ctx context.Context, leaseID string) error {
	if err := ValidateVaultPath(leaseID); err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]string{"lease_id": leaseID})
	status, _, err := c.call(ctx, http.MethodPut, "/v1/sys/leases/revoke", payload)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK, http.StatusNoContent, http.StatusNotFound:
		return nil
	}
	return statusError("revoke-lease", status)
}

// AppRoleSecretID is a newly generated AppRole secret id. SecretID is the raw
// secret: hand it to its consumer and drop it. Accessor is safe to store.
type AppRoleSecretID struct {
	SecretID string
	Accessor string
}

// RotateAppRoleSecretID has Vault generate a new secret id for role on the
// AppRole auth mount. It does not touch existing ones: destroy the previous
// accessor with DestroyAppRoleSecretIDAccessor once the new secret is verified
// to work.
func (c *Client) RotateAppRoleSecretID(ctx context.Context, mount, role string) (AppRoleSecretID, error) {
	path, err := appRolePath(mount, role, "secret-id")
	if err != nil {
		return AppRoleSecretID{}, err
	}
	status, body, err := c.call(ctx, http.MethodPost, path, []byte("{}"))
	if err != nil {
		return AppRoleSecretID{}, err
	}
	if status != http.StatusOK {
		return AppRoleSecretID{}, statusError("approle-secret-id", status)
	}
	var resp struct {
		Data *struct {
			SecretID string `json:"secret_id"`
			Accessor string `json:"secret_id_accessor"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &resp) != nil || resp.Data == nil || resp.Data.SecretID == "" || resp.Data.Accessor == "" {
		return AppRoleSecretID{}, errors.New("hubvault: vault approle-secret-id: malformed response")
	}
	return AppRoleSecretID{SecretID: resp.Data.SecretID, Accessor: resp.Data.Accessor}, nil
}

// DestroyAppRoleSecretIDAccessor destroys the AppRole secret id behind
// accessor. An accessor Vault no longer knows counts as destroyed.
func (c *Client) DestroyAppRoleSecretIDAccessor(ctx context.Context, mount, role, accessor string) error {
	path, err := appRolePath(mount, role, "secret-id-accessor/destroy")
	if err != nil {
		return err
	}
	if err := validateSegment("approle accessor", accessor); err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]string{"secret_id_accessor": accessor})
	status, _, err := c.call(ctx, http.MethodPost, path, payload)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK, http.StatusNoContent, http.StatusNotFound:
		return nil
	}
	return statusError("approle-destroy-accessor", status)
}

func appRolePath(mount, role, tail string) (string, error) {
	if err := ValidateVaultPath(mount); err != nil {
		return "", errors.New("hubvault: invalid approle mount")
	}
	if err := validateSegment("approle role", role); err != nil {
		return "", err
	}
	return "/v1/auth/" + mount + "/role/" + role + "/" + tail, nil
}

// KVv2Rotation names one key of a KV v2 secret to replace with fresh random
// bytes.
type KVv2Rotation struct {
	// Mount is the KV v2 mount, Path the secret under it, Key the field
	// inside the secret that is replaced. All required.
	Mount, Path, Key string
	// Bytes is the random length before encoding, MinSecretBytes..
	// MaxSecretBytes; zero means DefaultSecretBytes.
	Bytes int
	// Encoding is SecretEncodingBase64URL (default) or SecretEncodingHex.
	Encoding string
}

// RotatedKVv2Secret is the outcome of RotateKVv2Secret. Value is the raw new
// secret: hand it to its consumer and drop it.
type RotatedKVv2Secret struct {
	Value   string
	Version int64
}

// RotateKVv2Secret replaces req.Key in the KV v2 secret with a crypto/rand
// value, keeping every other key. It reads the current version and writes
// with options.cas set to it, so a concurrent writer is never overwritten; on
// a CAS miss it re-reads and retries a few times, then returns ErrCASConflict.
// A secret that does not exist yet is created (cas 0).
func (c *Client) RotateKVv2Secret(ctx context.Context, req KVv2Rotation) (RotatedKVv2Secret, error) {
	if err := ValidateVaultPath(req.Mount); err != nil {
		return RotatedKVv2Secret{}, errors.New("hubvault: invalid kv mount")
	}
	if err := ValidateVaultPath(req.Path); err != nil {
		return RotatedKVv2Secret{}, errors.New("hubvault: invalid kv path")
	}
	if req.Key == "" {
		return RotatedKVv2Secret{}, errors.New("hubvault: a kv key is required")
	}
	value, err := generateSecret(req.Bytes, req.Encoding)
	if err != nil {
		return RotatedKVv2Secret{}, err
	}
	url := "/v1/" + req.Mount + "/data/" + req.Path
	for range maxCASAttempts {
		version, data, err := c.readKVv2(ctx, url)
		if err != nil {
			return RotatedKVv2Secret{}, err
		}
		data[req.Key] = value
		payload, err := json.Marshal(map[string]any{"options": map[string]any{"cas": version}, "data": data})
		if err != nil {
			return RotatedKVv2Secret{}, errors.New("hubvault: kv write: encoding failed")
		}
		status, body, err := c.call(ctx, http.MethodPost, url, payload)
		if err != nil {
			return RotatedKVv2Secret{}, err
		}
		switch {
		case status == http.StatusOK:
			var resp struct {
				Data struct {
					Version int64 `json:"version"`
				} `json:"data"`
			}
			_ = json.Unmarshal(body, &resp)
			return RotatedKVv2Secret{Value: value, Version: resp.Data.Version}, nil
		case status == http.StatusBadRequest && errorsMention(body, "check-and-set"):
			continue
		}
		return RotatedKVv2Secret{}, statusError("kv-write", status)
	}
	return RotatedKVv2Secret{}, ErrCASConflict
}

// readKVv2 returns the current version and a private copy of the data of a KV
// v2 secret; version 0 and empty data when it does not exist. A soft-deleted
// latest version still has a version number a CAS write must quote.
func (c *Client) readKVv2(ctx context.Context, url string) (int64, map[string]any, error) {
	status, body, err := c.call(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, err
	}
	if status != http.StatusOK && status != http.StatusNotFound {
		return 0, nil, statusError("kv-read", status)
	}
	var resp struct {
		Data *struct {
			Data     map[string]any `json:"data"`
			Metadata struct {
				Version int64 `json:"version"`
			} `json:"metadata"`
		} `json:"data"`
	}
	data := map[string]any{}
	// UseNumber keeps integer siblings exact across the read-modify-write.
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(body)))
	dec.UseNumber()
	decodeErr := dec.Decode(&resp)
	if status == http.StatusNotFound {
		// Vault answers 404 with the metadata when the latest version is
		// soft-deleted or destroyed; the CAS write must quote that version.
		// An undecodable or empty body is a truly absent secret.
		if decodeErr == nil && resp.Data != nil && resp.Data.Metadata.Version > 0 {
			return resp.Data.Metadata.Version, data, nil
		}
		return 0, data, nil
	}
	if decodeErr != nil || resp.Data == nil || resp.Data.Data == nil || resp.Data.Metadata.Version <= 0 {
		// Fail closed without echoing the body: writing back a partial read
		// (a KV v1 mount, a truncated reply) would drop the sibling keys.
		return 0, nil, errors.New("hubvault: vault kv-read: malformed response")
	}
	for k, v := range resp.Data.Data {
		data[k] = v
	}
	return resp.Data.Metadata.Version, data, nil
}

func generateSecret(n int, encoding string) (string, error) {
	if n == 0 {
		n = DefaultSecretBytes
	}
	if n < MinSecretBytes || n > MaxSecretBytes {
		return "", fmt.Errorf("hubvault: secret length must be %d..%d bytes", MinSecretBytes, MaxSecretBytes)
	}
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "", errors.New("hubvault: generating a secret failed")
	}
	switch encoding {
	case "", SecretEncodingBase64URL:
		return base64.RawURLEncoding.EncodeToString(raw), nil
	case SecretEncodingHex:
		return hex.EncodeToString(raw), nil
	}
	return "", fmt.Errorf("hubvault: secret encoding must be %q or %q", SecretEncodingBase64URL, SecretEncodingHex)
}
