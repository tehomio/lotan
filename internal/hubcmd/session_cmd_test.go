package hubcmd

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

func runSession(t *testing.T, dsn string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	full := append([]string{"session"}, args...)
	full = append(full, "--db-dsn", dsn)
	code = run(context.Background(), full, &out, &errOut, nil)
	return code, out.String(), errOut.String()
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Human sessions expire and can be revoked
func TestSessionRevokeEndsOneSessionOrEveryOneOfAPerson(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "hub.sqlite")
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	now := time.Now()
	hashes := map[string]string{}
	for _, id := range []string{"s-1", "s-2", "s-3"} {
		_, hash, err := hubstore.NewSessionSecret()
		if err != nil {
			t.Fatal(err)
		}
		subject := "sub-ada"
		if id == "s-3" {
			subject = "sub-bob"
		}
		if _, err := st.CreateSession(ctx, hubstore.NewSession{
			SessionID: id, IDHash: hash, Subject: subject, Username: subject, Role: hubstore.RoleOperator, Host: "hub.test",
			IdleTimeout: time.Hour, AbsoluteExpiresAt: now.Add(4 * time.Hour), Now: now,
		}); err != nil {
			t.Fatal(err)
		}
		hashes[id] = hash
	}
	live := func(id string) bool {
		_, err := st.LookupSessionByHash(ctx, hashes[id], time.Now())
		return err == nil
	}

	if code, out, errOut := runSession(t, dsn, "list"); code != 0 || !strings.Contains(out, "s-1") || !strings.Contains(out, "sub-bob") {
		t.Fatalf("list = %d %q %q", code, out, errOut)
	}
	if code, _, errOut := runSession(t, dsn, "revoke", "s-1"); code != 0 {
		t.Fatalf("revoke s-1 = %d %q", code, errOut)
	}
	if live("s-1") || !live("s-2") || !live("s-3") {
		t.Fatal("revoking one session did not end exactly that session")
	}
	if code, _, errOut := runSession(t, dsn, "revoke", "--subject", "sub-ada"); code != 0 {
		t.Fatalf("revoke --subject = %d %q", code, errOut)
	}
	if live("s-2") || !live("s-3") {
		t.Fatal("revoking a person did not end exactly their sessions")
	}
	rows, err := st.ListAudit(ctx, hubstore.AuditFilter{Action: "session.revoke"})
	if err != nil || len(rows) != 2 {
		t.Fatalf("session.revoke audit = %+v %v, want both revocations", rows, err)
	}
	for _, args := range [][]string{{"revoke"}, {"revoke", "s-3", "--subject", "sub-bob"}, {"list", "extra"}, {"drop"}} {
		if code, _, _ := runSession(t, dsn, args...); code != 2 {
			t.Fatalf("session %v = %d, want usage error 2", args, code)
		}
	}
	if code, _, errOut := runSession(t, dsn, "revoke", "nobody"); code != 1 || !strings.Contains(errOut, "not found") {
		t.Fatalf("revoke unknown = %d %q, want 1 and not found", code, errOut)
	}
}
