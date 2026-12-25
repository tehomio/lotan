package hubvault

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestValidateVaultPathRefusesAmbiguousPaths(t *testing.T) {
	for _, ok := range []string{"secret", "kv/app/db", "auth/approle/login/abc123", "a-b_c.d"} {
		if err := ValidateVaultPath(ok); err != nil {
			t.Errorf("ValidateVaultPath(%q) = %v, want nil", ok, err)
		}
	}
	for name, bad := range map[string]string{
		"empty":            "",
		"leading slash":    "/kv/app",
		"trailing slash":   "kv/app/",
		"dot dot":          "kv/../sys",
		"dot segment":      "kv/./sys",
		"leading dot seg":  "./kv",
		"percent":          "kv/%2e%2e/sys",
		"space":            "kv/my app",
		"tab":              "kv/app\t",
		"newline":          "kv/app\nx",
		"nul":              "kv/app\x00",
		"query":            "kv/app?list=true",
		"fragment":         "kv/app#x",
		"empty segment":    "kv//app",
		"backslash":        `kv\app`,
		"unicode space":    "kv/app\u00a0x",
		"unicode newlines": "kv/app\u2028x",
	} {
		if err := ValidateVaultPath(bad); err == nil {
			t.Errorf("%s: ValidateVaultPath(%q) = nil, want an error", name, bad)
		}
	}
}

func TestRevokeLeaseID(t *testing.T) {
	v := newFakeRotateVault(t)
	c := newRotateClient(t, v)

	if err := c.RevokeLeaseID(context.Background(), "database/creds/app/abc"); err != nil {
		t.Fatalf("RevokeLeaseID: %v", err)
	}
	if len(v.leases) != 1 || v.leases[0] != "database/creds/app/abc" || v.methods["/v1/sys/leases/revoke"] != http.MethodPut {
		t.Fatalf("leases=%v methods=%v, want one PUT revoking the lease", v.leases, v.methods)
	}
	for status, want := range map[int]error{http.StatusOK: nil, http.StatusNotFound: nil, http.StatusForbidden: ErrReauth} {
		v.override["/v1/sys/leases/revoke"] = status
		if err := c.RevokeLeaseID(context.Background(), "x/y"); !errors.Is(err, want) {
			t.Errorf("status %d: err = %v, want %v", status, err, want)
		}
	}
	v.override["/v1/sys/leases/revoke"] = http.StatusInternalServerError
	if err := c.RevokeLeaseID(context.Background(), "x/y"); err == nil || strings.Contains(err.Error(), "boom") {
		t.Errorf("500: err = %v, want a status error without the response body", err)
	}
	if err := c.RevokeLeaseID(context.Background(), "../sys"); err == nil {
		t.Error("RevokeLeaseID accepted a path-traversal lease id")
	}
}

func TestRotateAppRoleSecretIDThenDestroyOldAccessor(t *testing.T) {
	v := newFakeRotateVault(t)
	c := newRotateClient(t, v)

	got, err := c.RotateAppRoleSecretID(context.Background(), "approle", "ci")
	if err != nil || got.SecretID != "new-secret-id-1" || got.Accessor != "acc-1" {
		t.Fatalf("RotateAppRoleSecretID = %+v, %v", got, err)
	}
	if v.methods["/v1/auth/approle/role/ci/secret-id"] != http.MethodPost {
		t.Fatalf("methods = %v, want a POST to the role's secret-id", v.methods)
	}
	if err := c.DestroyAppRoleSecretIDAccessor(context.Background(), "approle", "ci", "old-acc"); err != nil {
		t.Fatalf("DestroyAppRoleSecretIDAccessor: %v", err)
	}
	if len(v.destroyed) != 1 || v.destroyed[0] != "old-acc" {
		t.Fatalf("destroyed = %v, want the old accessor", v.destroyed)
	}

	for _, bad := range [][2]string{{"approle", "a/b"}, {"approle", ""}, {"/approle", "ci"}, {"app role", "ci"}} {
		if _, err := c.RotateAppRoleSecretID(context.Background(), bad[0], bad[1]); err == nil {
			t.Errorf("RotateAppRoleSecretID(%q, %q) succeeded", bad[0], bad[1])
		}
	}
	v.override["/v1/auth/approle/role/ci/secret-id"] = http.StatusForbidden
	if _, err := c.RotateAppRoleSecretID(context.Background(), "approle", "ci"); !errors.Is(err, ErrReauth) {
		t.Errorf("403: err = %v, want ErrReauth", err)
	}
}

func TestRotateKVv2SecretReplacesOneKeyAndKeepsSiblingsUnderCAS(t *testing.T) {
	v := newFakeRotateVault(t)
	v.kv["kv/app/db"] = &fakeKVSecret{version: 4, data: map[string]any{"user": "svc", "password": "old", "port": float64(5432)}}
	c := newRotateClient(t, v)

	got, err := c.RotateKVv2Secret(context.Background(), KVv2Rotation{Mount: "kv", Path: "app/db", Key: "password", Bytes: 24, Encoding: SecretEncodingHex})
	if err != nil {
		t.Fatalf("RotateKVv2Secret: %v", err)
	}
	if raw, err := hex.DecodeString(got.Value); err != nil || len(raw) != 24 || got.Version != 5 {
		t.Fatalf("result = %+v (decode err %v), want 24 hex bytes at version 5", got, err)
	}
	s := v.kv["kv/app/db"]
	if s.data["password"] != got.Value || s.data["user"] != "svc" || fmt.Sprint(s.data["port"]) != "5432" {
		t.Fatalf("stored data = %v, want only password replaced", s.data)
	}
	if len(v.casSeen) != 1 || v.casSeen[0] != 4 {
		t.Fatalf("cas = %v, want the read version 4", v.casSeen)
	}
}

func TestRotateKVv2SecretDefaultsToBase64URLAndCreatesMissingSecret(t *testing.T) {
	v := newFakeRotateVault(t)
	c := newRotateClient(t, v)

	got, err := c.RotateKVv2Secret(context.Background(), KVv2Rotation{Mount: "kv", Path: "new", Key: "token"})
	if err != nil {
		t.Fatalf("RotateKVv2Secret: %v", err)
	}
	if raw, err := base64.RawURLEncoding.DecodeString(got.Value); err != nil || len(raw) != DefaultSecretBytes {
		t.Fatalf("value %q does not decode to %d bytes (err %v)", got.Value, DefaultSecretBytes, err)
	}
	if len(v.casSeen) != 1 || v.casSeen[0] != 0 || v.kv["kv/new"].version != 1 {
		t.Fatalf("cas=%v stored=%+v, want a cas 0 create", v.casSeen, v.kv["kv/new"])
	}
}

func TestRotateKVv2SecretQuotesSoftDeletedVersionInCAS(t *testing.T) {
	v := newFakeRotateVault(t)
	v.kv["kv/app/db"] = &fakeKVSecret{version: 7, deleted: true}
	c := newRotateClient(t, v)

	got, err := c.RotateKVv2Secret(context.Background(), KVv2Rotation{Mount: "kv", Path: "app/db", Key: "password"})
	if err != nil {
		t.Fatalf("RotateKVv2Secret: %v", err)
	}
	if got.Version != 8 || len(v.casSeen) != 1 || v.casSeen[0] != 7 {
		t.Fatalf("version=%d cas=%v, want one write quoting the soft-deleted version 7", got.Version, v.casSeen)
	}
}

func TestRotateKVv2SecretRetriesCASMissThenGivesUp(t *testing.T) {
	v := newFakeRotateVault(t)
	v.kv["kv/app"] = &fakeKVSecret{version: 1, data: map[string]any{"k": "old", "other": "keep"}}
	c := newRotateClient(t, v)
	req := KVv2Rotation{Mount: "kv", Path: "app", Key: "k"}

	v.casMisses = 1
	got, err := c.RotateKVv2Secret(context.Background(), req)
	if err != nil {
		t.Fatalf("RotateKVv2Secret after one CAS miss: %v", err)
	}
	if v.kv["kv/app"].data["k"] != got.Value || v.kv["kv/app"].data["other"] != "keep" || len(v.casSeen) != 2 || v.casSeen[1] != 2 {
		t.Fatalf("stored=%v cas=%v, want a retry at the new version keeping siblings", v.kv["kv/app"].data, v.casSeen)
	}

	v.casMisses = 99
	if _, err := c.RotateKVv2Secret(context.Background(), req); !errors.Is(err, ErrCASConflict) {
		t.Fatalf("persistent CAS miss: err = %v, want ErrCASConflict", err)
	}
}

func TestRotateKVv2SecretRefusesBadInputAndNeverEchoesTheSecret(t *testing.T) {
	v := newFakeRotateVault(t)
	c := newRotateClient(t, v)
	for name, req := range map[string]KVv2Rotation{
		"short":        {Mount: "kv", Path: "a", Key: "k", Bytes: 8},
		"long":         {Mount: "kv", Path: "a", Key: "k", Bytes: 65},
		"encoding":     {Mount: "kv", Path: "a", Key: "k", Encoding: "base64"},
		"no key":       {Mount: "kv", Path: "a"},
		"bad path":     {Mount: "kv", Path: "../sys"},
		"bad mount":    {Mount: "/kv", Path: "a", Key: "k"},
		"path escapes": {Mount: "kv", Path: "a?x=1", Key: "k"},
	} {
		if _, err := c.RotateKVv2Secret(context.Background(), req); err == nil {
			t.Errorf("%s: RotateKVv2Secret succeeded", name)
		}
	}
	if len(v.casSeen) != 0 {
		t.Fatalf("a refused request reached Vault: %v", v.casSeen)
	}

	v.override["/v1/kv/data/a"] = http.StatusInternalServerError
	if _, err := c.RotateKVv2Secret(context.Background(), KVv2Rotation{Mount: "kv", Path: "a", Key: "k"}); err == nil || strings.Contains(err.Error(), "boom") || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("err = %v, want a bare HTTP 500", err)
	}
}

func TestRotateKVv2SecretFailsClosedOnMalformedRead(t *testing.T) {
	for name, raw := range map[string]string{
		"kv v1 shape":  `{"data":{"password":"old","other":"keep"}}`,
		"not json":     `<html>`,
		"null data":    `{"data":null}`,
		"no inner":     `{"data":{"metadata":{"version":3}}}`,
		"zero version": `{"data":{"data":{"a":"b"},"metadata":{"version":0}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			v := newFakeRotateVault(t)
			v.kvRaw = raw
			c := newRotateClient(t, v)
			_, err := c.RotateKVv2Secret(context.Background(), KVv2Rotation{Mount: "kv", Path: "a", Key: "password"})
			if err == nil || strings.Contains(err.Error(), "keep") {
				t.Fatalf("err = %v, want a malformed-response error with no body", err)
			}
			if len(v.casSeen) != 0 {
				t.Fatalf("a write was issued after a malformed read: %v", v.casSeen)
			}
		})
	}
}

func TestRotateKVv2SecretPreservesIntegerSiblings(t *testing.T) {
	v := newFakeRotateVault(t)
	v.kv["kv/a"] = &fakeKVSecret{version: 2, data: map[string]any{"password": "old"}}
	v.kvRaw = `{"data":{"data":{"password":"old","big":9007199254740993},"metadata":{"version":2}}}`
	c := newRotateClient(t, v)
	if _, err := c.RotateKVv2Secret(context.Background(), KVv2Rotation{Mount: "kv", Path: "a", Key: "password"}); err != nil {
		t.Fatal(err)
	}
	if got := v.lastWrite["big"]; fmt.Sprint(got) != "9007199254740993" {
		t.Fatalf("sibling = %v, want 9007199254740993 preserved", got)
	}
}

func newRotateClient(t *testing.T, v *fakeRotateVault) *Client {
	t.Helper()
	c, err := New(Config{Address: v.URL, Token: fakeServerToken})
	if err != nil {
		t.Fatal(err)
	}
	return c
}
