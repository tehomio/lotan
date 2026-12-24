package hubstore

import (
	"context"
	"path/filepath"
	"testing"
)

// TestMigrateAppliesSkippedVersionAfterLatest opens a SQLite store with one
// registered version withheld, so the store reaches the latest version with a
// hole below it (as a hub that ran v14 before another epic's v13 merged).
// Once that version is registered again, the next open applies it exactly
// once and keeps the rows written in the meantime, also across a reopen.
func TestMigrateAppliesSkippedVersionAfterLatest(t *testing.T) {
	ctx := context.Background()
	full := migrations
	t.Cleanup(func() { migrations = full })
	vers := SchemaVersions()
	if len(vers) < 2 {
		t.Fatalf("SchemaVersions() = %v, want >= 2 versions", vers)
	}
	skipped, latest := vers[len(vers)-2], vers[len(vers)-1]
	var withheld []migration
	for _, m := range full {
		if m.version != skipped {
			withheld = append(withheld, m)
		}
	}

	path := filepath.Join(t.TempDir(), "hub.sqlite")
	migrations = withheld
	s, err := Open(ctx, Config{DSN: path})
	if err != nil {
		t.Fatalf("open without v%d: %v", skipped, err)
	}
	if err := s.UpsertRepo(ctx, Repo{HubRepoID: "o/r", DoltHost: "h", DoltPort: 3306, DoltDatabase: "d", UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	_, hash := newTestSession(t, s, "sub-gap")
	_ = s.Close()
	if n := countMigrationRows(t, path, skipped); n != 0 {
		t.Fatalf("store opened without v%d records it %d times", skipped, n)
	}

	migrations = full
	for i := 0; i < 2; i++ { // apply the skipped version, then reopen
		s, err := Open(ctx, Config{DSN: path})
		if err != nil {
			t.Fatalf("open #%d with v%d registered: %v", i, skipped, err)
		}
		if _, err := s.GetRepo(ctx, "o/r"); err != nil {
			t.Fatalf("open #%d: repo: %v", i, err)
		}
		if got, err := s.LookupSessionByHash(ctx, hash, t0); err != nil || got.Subject != "sub-gap" {
			t.Fatalf("open #%d: session = %+v, %v", i, got, err)
		}
		_ = s.Close()
		if n := countMigrationRows(t, path, skipped); n != 1 {
			t.Fatalf("open #%d: v%d recorded %d times, want once", i, skipped, n)
		}
		if n := countMigrationRows(t, path, latest); n != 1 {
			t.Fatalf("open #%d: v%d recorded %d times, want once", i, latest, n)
		}
	}
}

func countMigrationRows(t *testing.T, path string, version int) int {
	t.Helper()
	db, err := openSQLite(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, version).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
