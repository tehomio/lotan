package hubstore

import (
	"context"
	"path/filepath"
	"testing"
)

// TestMigrateV11AfterV12KeepsDeployAuthAndAddsSecurityTables opens a SQLite
// store a released hub left at v1..v10 plus v12 (hub_deploy_auth shipped
// before the security tables of v11) holding a blanket deploy grant, and
// checks that opening it applies v11, keeps the grant, and that the security
// tables work through the public methods, also after a reopen.
func TestMigrateV11AfterV12KeepsDeployAuthAndAddsSecurityTables(t *testing.T) {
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
		if m.version == 11 {
			continue
		}
		if err := applyMigration(ctx, db, dialect{}, m, t0); err != nil {
			t.Fatal(err)
		}
	}
	for _, stmt := range []string{
		`INSERT INTO hub_repos (hub_repo_id, dolt_host, dolt_port, dolt_database, updated_at) VALUES ('o/r', 'h', 3306, 'd', ?)`,
		`INSERT INTO hub_deploy_auth (hub_repo_id, grant_id, granted_by, granted_at, no_expiry) VALUES ('o/r', 'g1', 'ops', ?, 1)`,
	} {
		if _, err := db.ExecContext(ctx, stmt, formatTime(t0)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `SELECT 1 FROM hub_security_findings`); err == nil {
		t.Fatal("store without v11 already has hub_security_findings")
	}
	_ = db.Close()

	for i := 0; i < 2; i++ { // upgrade and use the v11 tables, then reopen
		s, err := Open(ctx, Config{DSN: path})
		if err != nil {
			t.Fatalf("open #%d: %v", i, err)
		}
		if got, err := s.GetDeployAuth(ctx, "o/r"); err != nil || got.GrantID != "g1" || !got.NoExpiry || !got.ActiveAt(t0) {
			t.Fatalf("open #%d: deploy auth = %+v, %v; want the live no-expiry grant g1", i, got, err)
		}
		if i == 0 {
			if _, err := s.UpsertSecurityFinding(ctx, SecurityFinding{
				HubRepoID: "o/r", Fingerprint: "fp1", Kind: "cve", Severity: "high", Title: "CVE-1", FirstSeenAt: t0, LastSeenAt: t0,
			}); err != nil {
				t.Fatalf("hub_security_findings unusable after upgrade: %v", err)
			}
		}
		if got, err := s.GetSecurityFindingByFingerprint(ctx, "o/r", "fp1"); err != nil || got.Title != "CVE-1" {
			t.Fatalf("open #%d: security finding = %+v, %v", i, got, err)
		}
		_ = s.Close()
	}
}
