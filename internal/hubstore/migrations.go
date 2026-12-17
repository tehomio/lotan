package hubstore

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// migration is one forward-only, numbered schema step. Statements are plain
// DDL that is valid on both SQLite and Postgres.
type migration struct {
	version    int
	statements []string
}

// migrations is the ordered schema history. Never edit an applied entry:
// append a new version instead.
var migrations = []migration{
	{version: 1, statements: []string{
		`CREATE TABLE hub_repos (
  hub_repo_id     TEXT PRIMARY KEY,
  repo_name       TEXT NOT NULL DEFAULT '',
  dolt_host       TEXT NOT NULL,
  dolt_port       INTEGER NOT NULL,
  dolt_database   TEXT NOT NULL,
  dolt_prefix     TEXT NOT NULL DEFAULT '',
  git_remote_url  TEXT NOT NULL DEFAULT '',
  default_branch  TEXT NOT NULL DEFAULT 'main',
  config_override INTEGER NOT NULL DEFAULT 0,
  updated_at      TEXT NOT NULL
)`,
		`CREATE TABLE hub_drains (
  hub_repo_id     TEXT NOT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  bead_id         TEXT NOT NULL,
  kind            TEXT NOT NULL CHECK (kind IN ('epic', 'bead')),
  rank            INTEGER NOT NULL,
  max_priority    INTEGER,
  note            TEXT NOT NULL DEFAULT '',
  set_by          TEXT NOT NULL DEFAULT '',
  set_at          TEXT NOT NULL,
  allowed_json    TEXT NOT NULL DEFAULT '[]',
  closeout_json   TEXT,
  closeout_fails  INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (hub_repo_id, bead_id)
)`,
		`CREATE TABLE hub_leases (
  lease_id          TEXT PRIMARY KEY,
  hub_repo_id       TEXT NOT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  bead_id           TEXT NOT NULL,
  worker_client_id  TEXT NOT NULL,
  worker_session_id TEXT NOT NULL,
  fencing_token     INTEGER NOT NULL,
  state             TEXT NOT NULL CHECK (state IN ('pending_ack','active','completing','released','expired','aborted')),
  workflow          TEXT NOT NULL DEFAULT 'build',
  target_branch     TEXT NOT NULL DEFAULT '',
  drain_epic        TEXT NOT NULL DEFAULT '',
  claimed_at        TEXT NOT NULL,
  expires_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL,
  release_reason    TEXT NOT NULL DEFAULT ''
)`,
		`CREATE UNIQUE INDEX idx_hub_leases_one_active
  ON hub_leases (hub_repo_id, bead_id)
  WHERE state IN ('pending_ack', 'active', 'completing')`,
		`CREATE INDEX idx_hub_leases_expiry
  ON hub_leases (expires_at)
  WHERE state IN ('pending_ack', 'active')`,
		`CREATE TABLE hub_tokens (
  token_id      TEXT PRIMARY KEY,
  name          TEXT NOT NULL UNIQUE,
  token_hash    TEXT NOT NULL UNIQUE,
  role          TEXT NOT NULL CHECK (role IN ('worker', 'admin')),
  repos_json    TEXT NOT NULL,
  source        TEXT NOT NULL CHECK (source IN ('db', 'config')),
  created_at    TEXT NOT NULL,
  revoked_at    TEXT,
  last_used_at  TEXT
)`,
	}},
}

// migrate applies every migration not yet recorded in schema_migrations, each
// in its own transaction. It is idempotent: a fully migrated store is a no-op.
func migrate(ctx context.Context, db *sql.DB, d dialect, now time.Time) error {
	if _, err := db.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		return fmt.Errorf("hubstore: create schema_migrations: %w", err)
	}
	for _, m := range migrations {
		if err := applyMigration(ctx, db, d, m, now); err != nil {
			return fmt.Errorf("hubstore: migration v%d: %w", m.version, err)
		}
	}
	return nil
}

func applyMigration(ctx context.Context, db *sql.DB, d dialect, m migration, now time.Time) (err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	var n int
	if err = tx.QueryRowContext(ctx, d.rebind(`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`), m.version).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return tx.Rollback()
	}
	for _, stmt := range m.statements {
		if _, err = tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx,
		d.rebind(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`), m.version, formatTime(now)); err != nil {
		return err
	}
	return tx.Commit()
}
