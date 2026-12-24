package hubstore

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
)

// TestMigrateAppliesSkippedVersionAfterLatest models a hub that already
// reached the latest version when a lower, never-applied version is
// registered (as a hub that ran v14 before another epic's v13 merged). The
// skipped version is synthetic, an unused number below the latest whose SQL
// only creates a probe table, so the test neither depends on which real
// migrations exist nor assumes they are independent of each other. The next
// open applies it exactly once and keeps the rows written before, also across
// a reopen.
func TestMigrateAppliesSkippedVersionAfterLatest(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.sqlite")
	s, err := Open(ctx, Config{DSN: path})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertRepo(ctx, Repo{HubRepoID: "o/r", DoltHost: "h", DoltPort: 3306, DoltDatabase: "d", UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	_, hash := newTestSession(t, s, "sub-gap")
	_ = s.Close()

	latest := LatestSchemaVersion()
	skipped := 0
	for slices.Contains(SchemaVersions(), skipped) {
		skipped++
	}
	if skipped >= latest {
		t.Fatalf("no unused version below latest v%d", latest)
	}
	full := migrations
	t.Cleanup(func() { migrations = full })
	migrations = append(slices.Clip(full), migration{version: skipped, statements: []string{
		`CREATE TABLE gap_probe (id INTEGER PRIMARY KEY)`,
	}})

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
		if !probeTableExists(t, path) {
			t.Fatalf("open #%d: v%d probe table missing", i, skipped)
		}
	}
}

func probeTableExists(t *testing.T, path string) bool {
	t.Helper()
	db, err := openSQLite(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'gap_probe'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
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
