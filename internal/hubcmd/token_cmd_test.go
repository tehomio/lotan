package hubcmd

import (
	"bytes"
	"context"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/hubstore"
)

func runToken(t *testing.T, dsn string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	full := append([]string{"token"}, args...)
	full = append(full, "--db-dsn", dsn)
	code = run(context.Background(), full, &out, &errOut, nil)
	return code, out.String(), errOut.String()
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#`lotan-server token` administration subcommands and serve flags
func TestTokenMintListRevokeAgainstTheStore(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "hub.sqlite")

	code, out, errOut := runToken(t, dsn, "mint", "--name", "ci-mac", "--repos", "org/app, org/lib")
	if code != 0 {
		t.Fatalf("mint = %d, stderr %q", code, errOut)
	}
	raw := strings.TrimSpace(out)
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(raw) {
		t.Fatalf("mint stdout = %q, want one 64-hex token", out)
	}

	st, err := hubstore.Open(context.Background(), hubstore.Config{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	tok, err := st.LookupTokenByHash(context.Background(), hubstore.HashToken(raw))
	if err != nil || tok.Name != "ci-mac" || tok.Role != hubstore.RoleWorker || strings.Join(tok.Repos, ",") != "org/app,org/lib" {
		t.Fatalf("stored token = %+v, %v", tok, err)
	}

	code, out, errOut = runToken(t, dsn, "list")
	if code != 0 || !strings.Contains(out, "ci-mac") || !strings.Contains(out, "org/app,org/lib") || !strings.Contains(out, "active") {
		t.Fatalf("list = %d %q %q", code, out, errOut)
	}
	if strings.Contains(out, raw) || strings.Contains(out, tok.TokenHash) || strings.Contains(errOut, raw) {
		t.Fatalf("list leaked the secret or its hash: %q", out)
	}

	if code, _, errOut = runToken(t, dsn, "mint", "--name", "ci-mac", "--repos", "org/app"); code != 1 || !strings.Contains(errOut, "already exists") {
		t.Fatalf("duplicate mint = %d %q, want 1 and exists", code, errOut)
	}

	if code, _, errOut = runToken(t, dsn, "revoke", "ci-mac"); code != 0 {
		t.Fatalf("revoke = %d %q", code, errOut)
	}
	if _, err := st.LookupTokenByHash(context.Background(), hubstore.HashToken(raw)); err == nil {
		t.Fatal("a revoked token still authenticates")
	}
	if _, out, _ = runToken(t, dsn, "list"); !strings.Contains(out, "revoked") {
		t.Fatalf("list after revoke = %q, want revoked", out)
	}
	if code, _, errOut = runToken(t, dsn, "revoke", "nobody"); code != 1 || !strings.Contains(errOut, "not found") {
		t.Fatalf("revoke unknown = %d %q, want 1 and not found", code, errOut)
	}
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#`lotan-server token` administration subcommands and serve flags
func TestTokenMintRejectsBadInput(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "hub.sqlite")
	for _, args := range [][]string{
		{"mint", "--repos", "org/app"},
		{"mint", "--name", "w"},
		{"mint", "--name", "w", "--repos", "not-a-repo"},
		{"mint", "--name", "w", "--repos", "*,org/app"},
		{"mint", "--name", "w", "--repos", "org/app", "--role", "root"},
		{"revoke"},
		{"bogus"},
	} {
		if code, out, _ := runToken(t, dsn, args...); code != 2 || out != "" {
			t.Errorf("token %q = %d stdout %q, want usage error 2 with no stdout", args, code, out)
		}
	}
	if code, _, _ := runToken(t, dsn, "mint", "--name", "root", "--role", "admin"); code != 0 {
		t.Errorf("admin mint without --repos = %d, want 0 (defaults to *)", code)
	}
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#`lotan-server token` administration subcommands and serve flags
func TestTokenMintSupervisorRole(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "hub.sqlite")
	code, out, errOut := runToken(t, dsn, "mint", "--name", "sup", "--role", "supervisor", "--repos", "org/app")
	if code != 0 {
		t.Fatalf("mint supervisor = %d, stderr %q", code, errOut)
	}
	st, err := hubstore.Open(context.Background(), hubstore.Config{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	tok, err := st.LookupTokenByHash(context.Background(), hubstore.HashToken(strings.TrimSpace(out)))
	if err != nil || tok.Role != hubstore.RoleSupervisor || strings.Join(tok.Repos, ",") != "org/app" {
		t.Fatalf("stored token = %+v, %v", tok, err)
	}
	if code, _, _ = runToken(t, dsn, "mint", "--name", "sup2", "--role", "supervisor"); code != 2 {
		t.Fatalf("supervisor mint without --repos = %d, want 2", code)
	}
}
