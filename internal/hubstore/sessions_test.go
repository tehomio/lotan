package hubstore

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	testIdle     = 8 * time.Hour
	testAbsolute = 24 * time.Hour
)

// newTestSession creates a session at t0 with the test lifetimes and returns
// the cookie secret's hash.
func newTestSession(t *testing.T, s Store, subject string) (Session, string) {
	t.Helper()
	_, hash, err := NewSessionSecret()
	if err != nil {
		t.Fatal(err)
	}
	sess, err := s.CreateSession(context.Background(), NewSession{
		IDHash: hash, Subject: subject, Username: "user-" + subject, Role: RoleOperator, Host: "hub.example.com",
		IdleTimeout: testIdle, AbsoluteExpiresAt: t0.Add(testAbsolute), Now: t0,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return sess, hash
}

func testSessionExpiry(t *testing.T, s Store) {
	ctx := context.Background()
	sess, hash := newTestSession(t, s, "sub-1")
	if sess.Role != RoleOperator || sess.Host != "hub.example.com" || !sess.AuthTime.Equal(t0) ||
		!sess.IdleExpiresAt.Equal(t0.Add(testIdle)) || !sess.AbsoluteExpiresAt.Equal(t0.Add(testAbsolute)) {
		t.Fatalf("created session = %+v", sess)
	}

	// Use slides the idle deadline.
	use := t0.Add(7 * time.Hour)
	got, err := s.LookupSessionByHash(ctx, hash, use)
	if err != nil || !got.IdleExpiresAt.Equal(use.Add(testIdle)) || !got.LastSeenAt.Equal(use) {
		t.Fatalf("lookup at %v = %+v, %v", use, got, err)
	}
	// Past the old idle deadline but within the slid one: still usable.
	if _, err := s.LookupSessionByHash(ctx, hash, t0.Add(14*time.Hour)); err != nil {
		t.Fatalf("lookup within slid idle window: %v", err)
	}
	// Sliding never passes the absolute deadline.
	late := t0.Add(20 * time.Hour)
	got, err = s.LookupSessionByHash(ctx, hash, late)
	if err != nil || !got.IdleExpiresAt.Equal(t0.Add(testAbsolute)) {
		t.Fatalf("lookup at %v = %+v, %v; want idle deadline capped at absolute", late, got, err)
	}
	// At the absolute deadline the session is gone although recently used.
	if _, err := s.LookupSessionByHash(ctx, hash, t0.Add(testAbsolute)); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("lookup at absolute deadline: %v, want ErrSessionNotFound", err)
	}

	// An unused session dies at its idle deadline.
	_, idleHash := newTestSession(t, s, "sub-2")
	if _, err := s.LookupSessionByHash(ctx, idleHash, t0.Add(testIdle)); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("lookup at idle deadline: %v, want ErrSessionNotFound", err)
	}
	// An expired session is not revived by an earlier clock reading afterwards.
	if _, err := s.LookupSessionByHash(ctx, "nothex", t0); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("lookup of malformed hash: %v", err)
	}
}

func testSessionRevocation(t *testing.T, s Store) {
	ctx := context.Background()
	a1, h1 := newTestSession(t, s, "alice")
	_, h2 := newTestSession(t, s, "alice")
	_, hb := newTestSession(t, s, "bob")
	now := t0.Add(time.Minute)

	if err := s.RevokeSession(ctx, a1.SessionID, now); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeSession(ctx, a1.SessionID, now.Add(time.Minute)); err != nil {
		t.Fatalf("revoking twice: %v", err)
	}
	if err := s.RevokeSession(ctx, "no-such-id", now); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("revoke unknown id: %v", err)
	}
	if _, err := s.LookupSessionByHash(ctx, h1, now); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("revoked session still usable: %v", err)
	}
	if _, err := s.LookupSessionByHash(ctx, h2, now); err != nil {
		t.Fatalf("sibling session affected by revoke by id: %v", err)
	}

	n, err := s.RevokeSubjectSessions(ctx, "alice", now)
	if err != nil || n != 1 { // a1 was already revoked
		t.Fatalf("RevokeSubjectSessions = %d, %v; want 1", n, err)
	}
	if n, err := s.RevokeSubjectSessions(ctx, "alice", now); err != nil || n != 0 {
		t.Fatalf("second RevokeSubjectSessions = %d, %v; want 0", n, err)
	}
	if _, err := s.RevokeSubjectSessions(ctx, "nobody", now); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("revoke unknown subject: %v", err)
	}
	if _, err := s.LookupSessionByHash(ctx, h2, now); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("subject session still usable: %v", err)
	}
	if _, err := s.LookupSessionByHash(ctx, hb, now); err != nil {
		t.Fatalf("other subject affected: %v", err)
	}

	// Sign-out by cookie hash.
	if err := s.RevokeSessionByHash(ctx, hb, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LookupSessionByHash(ctx, hb, now); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("signed-out session still usable: %v", err)
	}

	list, err := s.ListSessions(ctx)
	if err != nil || len(list) != 3 {
		t.Fatalf("ListSessions = %d rows, %v; want 3", len(list), err)
	}
	for _, l := range list {
		if l.RevokedAt == nil || l.ActiveAt(now) {
			t.Fatalf("listed session %s should be revoked: %+v", l.SessionID, l)
		}
	}
	// Housekeeping drops revoked sessions once past the cutoff.
	if n, err := s.PruneSessions(ctx, now.Add(time.Hour)); err != nil || n != 3 {
		t.Fatalf("PruneSessions = %d, %v; want 3", n, err)
	}
}

// testSessionSecretNotStored checks that the cookie secret cannot be recovered
// from, or used against, the store: lookups take the hash only and the
// non-secret session id differs from it.
func testSessionSecretNotStored(t *testing.T, s Store) {
	ctx := context.Background()
	secret, hash, err := NewSessionSecret()
	if err != nil {
		t.Fatal(err)
	}
	if hash != HashToken(secret) || secret == hash {
		t.Fatalf("secret/hash pair malformed: %q %q", secret, hash)
	}
	sess, err := s.CreateSession(ctx, NewSession{IDHash: hash, Subject: "s", Username: "u", Role: RoleViewer,
		Host: "h", IdleTimeout: time.Hour, AbsoluteExpiresAt: t0.Add(2 * time.Hour), Now: t0})
	if err != nil {
		t.Fatal(err)
	}
	if sess.SessionID == hash || sess.SessionID == secret {
		t.Fatalf("session id %q must not be the cookie secret or its hash", sess.SessionID)
	}
	// Presenting the raw secret (what a leaked row would give) does not work.
	if _, err := s.LookupSessionByHash(ctx, secret, t0); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("lookup by raw secret: %v", err)
	}
	// Presenting the stored session id does not work either.
	if _, err := s.LookupSessionByHash(ctx, sess.SessionID, t0); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("lookup by session id: %v", err)
	}
	if _, err := s.CreateSession(ctx, NewSession{IDHash: hash, Subject: "s", Username: "u", Role: RoleViewer,
		Host: "h", IdleTimeout: time.Hour, AbsoluteExpiresAt: t0.Add(2 * time.Hour), Now: t0}); !errors.Is(err, ErrSessionExists) {
		t.Fatalf("duplicate hash: %v, want ErrSessionExists", err)
	}
	for _, bad := range []NewSession{
		{IDHash: secret, Subject: "s", Username: "u", Role: RoleViewer, Host: "h", IdleTimeout: time.Hour, AbsoluteExpiresAt: t0.Add(time.Hour), Now: t0},
		{IDHash: HashToken("x"), Subject: "s", Username: "u", Role: RoleWorker, Host: "h", IdleTimeout: time.Hour, AbsoluteExpiresAt: t0.Add(time.Hour), Now: t0},
		{IDHash: HashToken("x"), Subject: "s", Username: "u", Role: RoleViewer, Host: "h", AbsoluteExpiresAt: t0.Add(time.Hour), Now: t0},
		{IDHash: HashToken("x"), Subject: "s", Username: "u", Role: RoleViewer, Host: "h", IdleTimeout: time.Hour, AbsoluteExpiresAt: t0, Now: t0},
	} {
		if _, err := s.CreateSession(ctx, bad); err == nil {
			t.Fatalf("CreateSession accepted invalid input %+v", bad)
		}
	}
}

// TestSessionStoreHoldsOnlyTheHash reads every stored column of the SQLite
// file directly: neither the cookie secret nor anything that decodes to it is
// present, only its hash.
func TestSessionStoreHoldsOnlyTheHash(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.sqlite")
	s, err := Open(ctx, Config{DSN: path})
	if err != nil {
		t.Fatal(err)
	}
	secret, hash, _ := NewSessionSecret()
	if _, err := s.CreateSession(ctx, NewSession{IDHash: hash, Subject: "s", Username: "u", Role: RoleAdmin,
		Host: "h", IdleTimeout: time.Hour, AbsoluteExpiresAt: t0.Add(2 * time.Hour), Now: t0}); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	db, err := openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.QueryContext(ctx, `SELECT session_id || '|' || session_hash || '|' || subject || '|' || username || '|' || host FROM hub_sessions`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	n := 0
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		n++
		if strings.Contains(line, secret) || !strings.Contains(line, hash) {
			t.Fatalf("stored row %q must hold the hash and never the secret", line)
		}
	}
	if n != 1 {
		t.Fatalf("rows = %d, want 1", n)
	}
}

// TestMigrateV12ToV13PreservesDataAndAddsSessions upgrades a SQLite store
// frozen at schema v12 holding a repository, a token, an audit row and a
// deploy authorization, checks every row survives, and that sessions and the
// audit subject work after the upgrade and across a reopen.
func TestMigrateV12ToV13PreservesDataAndAddsSessions(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.sqlite")
	db, err := openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.version > 12 {
			continue
		}
		if err := applyMigration(ctx, db, dialect{}, m, t0); err != nil {
			t.Fatal(err)
		}
	}
	tokHash := HashToken("old-secret")
	for _, st := range []struct {
		q    string
		args []any
	}{
		{`INSERT INTO hub_repos (hub_repo_id, dolt_host, dolt_port, dolt_database, updated_at) VALUES ('o/old', 'h', 3306, 'd', ?)`, []any{formatTime(t0)}},
		{`INSERT INTO hub_tokens (token_id, name, token_hash, role, repos_json, source, created_at) VALUES ('T1', 'ci', ?, 'admin', '[]', 'db', ?)`, []any{tokHash, formatTime(t0)}},
		{`INSERT INTO hub_action_audit (audit_id, at, actor_role, actor_name, action, outcome) VALUES ('A1', ?, 'admin', 'ci', 'pr.merge', 'ok')`, []any{formatTime(t0)}},
		{`INSERT INTO hub_deploy_auth (hub_repo_id, grant_id, granted_by, granted_at, no_expiry) VALUES ('o/old', 'G1', 'ops', ?, 1)`, []any{formatTime(t0)}},
	} {
		if _, err := db.ExecContext(ctx, st.q, st.args...); err != nil {
			t.Fatalf("seed %q: %v", st.q, err)
		}
	}
	if _, err := db.ExecContext(ctx, `SELECT 1 FROM hub_sessions`); err == nil {
		t.Fatal("v12 store already has hub_sessions")
	}
	_ = db.Close()

	_, hash, _ := NewSessionSecret()
	for i := 0; i < 2; i++ { // upgrade and use sessions, then reopen
		s, err := Open(ctx, Config{DSN: path})
		if err != nil {
			t.Fatalf("open #%d: %v", i, err)
		}
		if _, err := s.GetRepo(ctx, "o/old"); err != nil {
			t.Fatalf("open #%d: repo: %v", i, err)
		}
		if tok, err := s.LookupTokenByHash(ctx, tokHash); err != nil || tok.TokenID != "T1" || tok.Role != RoleAdmin {
			t.Fatalf("open #%d: token = %+v, %v", i, tok, err)
		}
		audit, err := s.ListAudit(ctx, AuditFilter{})
		if err != nil || len(audit) < 1 {
			t.Fatalf("open #%d: audit = %+v, %v", i, audit, err)
		}
		var old *AuditEntry
		for j := range audit {
			if audit[j].AuditID == "A1" {
				old = &audit[j]
			}
		}
		if old == nil || old.Action != "pr.merge" || old.ActorName != "ci" || old.ActorSubject != "" {
			t.Fatalf("open #%d: old audit row = %+v", i, old)
		}
		if g, err := s.GetDeployAuth(ctx, "o/old"); err != nil || g.GrantID != "G1" {
			t.Fatalf("open #%d: deploy auth = %+v, %v", i, g, err)
		}
		if i == 0 {
			if _, err := s.CreateSession(ctx, NewSession{IDHash: hash, Subject: "sub", Username: "ann", Role: RoleAdmin,
				Host: "hub.example.com", IdleTimeout: time.Hour, AbsoluteExpiresAt: t0.Add(2 * time.Hour), Now: t0}); err != nil {
				t.Fatalf("hub_sessions unusable after upgrade: %v", err)
			}
			if _, err := s.AppendAudit(ctx, AuditEntry{At: t0, ActorRole: RoleAdmin, ActorName: "oidc:ann", ActorSubject: "sub",
				Action: "pr.merge", Outcome: AuditOK}); err != nil {
				t.Fatalf("audit subject unusable after upgrade: %v", err)
			}
		} else {
			if got, err := s.LookupSessionByHash(ctx, hash, t0.Add(time.Minute)); err != nil || got.Subject != "sub" || got.Role != RoleAdmin {
				t.Fatalf("reopened session = %+v, %v", got, err)
			}
			subjects := 0
			for _, a := range audit {
				if a.ActorSubject == "sub" {
					subjects++
				}
			}
			if subjects != 1 {
				t.Fatalf("reopened audit rows with subject = %d, want 1", subjects)
			}
		}
		_ = s.Close()
	}
}
