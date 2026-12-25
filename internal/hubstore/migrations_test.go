package hubstore

import (
	"context"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

func TestRegisteredTimestampMigrationsApplyInAscendingOrder(t *testing.T) {
	orig := slices.Clone(registeredMigrations)
	t.Cleanup(func() { registeredMigrations = orig })

	// Register out of order to verify allMigrations sorts ascending before execution.
	// 2026122402 depends on the table created by 2026122401, so out-of-order execution would fail.
	const vEarlier = 2026122401
	const vLater = 2026122402
	registerMigration(migration{
		version: vLater,
		statements: []string{
			`INSERT INTO ts_mig_order_probe (id, note) VALUES (1, 'applied-second')`,
		},
	})
	registerMigration(migration{
		version: vEarlier,
		statements: []string{
			`CREATE TABLE ts_mig_order_probe (id INTEGER PRIMARY KEY, note TEXT NOT NULL)`,
		},
	})

	versions := SchemaVersions()
	if !slices.IsSorted(versions) {
		t.Fatalf("SchemaVersions() not sorted ascending: %v", versions)
	}
	if LatestSchemaVersion() != vLater {
		t.Fatalf("LatestSchemaVersion() = %d, want %d", LatestSchemaVersion(), vLater)
	}
	if len(versions) < 2 || versions[len(versions)-2] != vEarlier || versions[len(versions)-1] != vLater {
		t.Fatalf("SchemaVersions() tail = %v, want [..., %d, %d]", versions, vEarlier, vLater)
	}

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.sqlite")

	// Open twice to verify initial application and idempotency.
	for i := 0; i < 2; i++ {
		s, err := Open(ctx, Config{DSN: path})
		if err != nil {
			t.Fatalf("open #%d: %v", i, err)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("close #%d: %v", i, err)
		}
	}

	db, err := openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	// Verify schema_migrations schema is untouched (only version + applied_at).
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(schema_migrations)`)
	if err != nil {
		t.Fatal(err)
	}
	var cols []string
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, name)
	}
	_ = rows.Close()
	if !reflect.DeepEqual(cols, []string{"version", "applied_at"}) {
		t.Fatalf("schema_migrations columns = %v, want [version applied_at]", cols)
	}

	// Verify both timestamped versions were recorded once and the dependent row exists.
	for _, v := range []int{vEarlier, vLater} {
		if n := countMigrationRows(t, path, v); n != 1 {
			t.Fatalf("version %d recorded %d times, want 1", v, n)
		}
	}
	var note string
	if err := db.QueryRowContext(ctx, `SELECT note FROM ts_mig_order_probe WHERE id = 1`).Scan(&note); err != nil || note != "applied-second" {
		t.Fatalf("ts_mig_order_probe row = %q, %v; want applied-second", note, err)
	}

	// Simulate an older binary that only knows legacy migrations: opening the
	// already-migrated store must succeed without schema errors.
	registeredMigrations = orig
	oldStore, err := Open(ctx, Config{DSN: path})
	if err != nil {
		t.Fatalf("older binary open: %v", err)
	}
	if err := oldStore.Close(); err != nil {
		t.Fatalf("older binary close: %v", err)
	}
}

func TestRegisterMigrationPanicsOnInvalidOrDuplicateVersion(t *testing.T) {
	orig := slices.Clone(registeredMigrations)
	t.Cleanup(func() { registeredMigrations = orig })

	registerMigration(migration{version: 2026122499})

	tests := []struct {
		name    string
		version int
	}{
		{"zero", 0},
		{"negative", -5},
		{"exceeds int32", math.MaxInt32 + 1},
		{"duplicate legacy", 1},
		{"duplicate registered", 2026122499},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("registerMigration(version=%d) did not panic", tc.version)
				}
			}()
			registerMigration(migration{version: tc.version})
		})
	}
}
