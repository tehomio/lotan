package hubstore

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// migration is one forward-only, numbered schema step. Statements are plain
// DDL that is valid on both SQLite and Postgres; sqlite and postgres hold the
// few dialect-specific statements, run after the shared ones.
type migration struct {
	version    int
	statements []string
	sqlite     []string
	postgres   []string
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
	{
		version: 2,
		// hub_tokens.role gains 'supervisor'. SQLite cannot alter a CHECK in
		// place, so the table is rebuilt (rows preserved; nothing references
		// hub_tokens). Postgres replaces the inline constraint, whose
		// auto-generated name is hub_tokens_role_check.
		sqlite: []string{
			`CREATE TABLE hub_tokens_v2 (
  token_id      TEXT PRIMARY KEY,
  name          TEXT NOT NULL UNIQUE,
  token_hash    TEXT NOT NULL UNIQUE,
  role          TEXT NOT NULL CHECK (role IN ('worker', 'admin', 'supervisor')),
  repos_json    TEXT NOT NULL,
  source        TEXT NOT NULL CHECK (source IN ('db', 'config')),
  created_at    TEXT NOT NULL,
  revoked_at    TEXT,
  last_used_at  TEXT
)`,
			`INSERT INTO hub_tokens_v2 (token_id, name, token_hash, role, repos_json, source, created_at, revoked_at, last_used_at)
SELECT token_id, name, token_hash, role, repos_json, source, created_at, revoked_at, last_used_at FROM hub_tokens`,
			`DROP TABLE hub_tokens`,
			`ALTER TABLE hub_tokens_v2 RENAME TO hub_tokens`,
		},
		postgres: []string{
			`ALTER TABLE hub_tokens DROP CONSTRAINT IF EXISTS hub_tokens_role_check`,
			`ALTER TABLE hub_tokens ADD CONSTRAINT hub_tokens_role_check CHECK (role IN ('worker', 'admin', 'supervisor'))`,
		},
		statements: []string{
			`CREATE TABLE hub_approvals (
  approval_id   TEXT PRIMARY KEY,
  hub_repo_id   TEXT NOT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  kind          TEXT NOT NULL,
  target_ref    TEXT NOT NULL DEFAULT '',
  summary       TEXT NOT NULL,
  details_json  TEXT NOT NULL DEFAULT '{}',
  status        TEXT NOT NULL CHECK (status IN ('pending','approved','rejected','withdrawn')),
  decided_by    TEXT NOT NULL DEFAULT '',
  decision_note TEXT NOT NULL DEFAULT '',
  created_at    TEXT NOT NULL,
  resolved_at   TEXT
)`,
			`CREATE INDEX idx_hub_approvals_pending ON hub_approvals (hub_repo_id, status)`,
			`CREATE TABLE hub_action_audit (
  audit_id       TEXT PRIMARY KEY,
  at             TEXT NOT NULL,
  actor_role     TEXT NOT NULL,
  actor_name     TEXT NOT NULL,
  actor_token_id TEXT NOT NULL DEFAULT '',
  hub_repo_id    TEXT NOT NULL DEFAULT '',
  action         TEXT NOT NULL,
  target         TEXT NOT NULL DEFAULT '',
  outcome        TEXT NOT NULL CHECK (outcome IN ('ok','denied','failed')),
  reason         TEXT NOT NULL DEFAULT '',
  detail_json    TEXT NOT NULL DEFAULT '{}'
)`,
			`CREATE INDEX idx_hub_action_audit_repo_at ON hub_action_audit (hub_repo_id, at)`,
			`CREATE TABLE hub_release_train (
  hub_repo_id        TEXT PRIMARY KEY REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  mode               TEXT NOT NULL DEFAULT 'accepting-capabilities' CHECK (mode IN ('patch-only','accepting-capabilities')),
  last_major_tag     TEXT NOT NULL DEFAULT '',
  deploy_hold        INTEGER NOT NULL DEFAULT 0,
  release_hold       INTEGER NOT NULL DEFAULT 0,
  hold_reason        TEXT NOT NULL DEFAULT '',
  prompt_approval_id TEXT NOT NULL DEFAULT '',
  updated_by         TEXT NOT NULL DEFAULT '',
  updated_at         TEXT NOT NULL
)`,
			`CREATE TABLE hub_reset_counters (
  scope_key  TEXT PRIMARY KEY,
  count      INTEGER NOT NULL DEFAULT 0,
  updated_at TEXT NOT NULL
)`,
			`CREATE TABLE hub_vault_leases (
  lease_id       TEXT PRIMARY KEY REFERENCES hub_leases(lease_id) ON DELETE CASCADE,
  token_accessor TEXT NOT NULL,
  policy_name    TEXT NOT NULL,
  minted_at      TEXT NOT NULL,
  expires_at     TEXT NOT NULL,
  revoked_at     TEXT
)`,
		},
	},
	{
		version: 3,
		statements: []string{
			`CREATE TABLE hub_flow_state (
  flow_name      TEXT NOT NULL,
  state_key      TEXT NOT NULL,
  schema_version INTEGER NOT NULL DEFAULT 1,
  state_json     TEXT NOT NULL DEFAULT '{}',
  updated_at     TEXT NOT NULL,
  PRIMARY KEY (flow_name, state_key)
)`,
		},
	},
	{
		version: 4,
		// hub_release_train.mode now defaults to 'patch-only' and
		// hub_pr_sync_state tracks continuous PR branch sync. SQLite cannot
		// alter a column default, so hub_release_train is rebuilt with every
		// row copied verbatim (existing 'accepting-capabilities' rows are
		// preserved; nothing references hub_release_train). Postgres just
		// swaps the default.
		sqlite: []string{
			`CREATE TABLE hub_release_train_v4 (
  hub_repo_id        TEXT PRIMARY KEY REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  mode               TEXT NOT NULL DEFAULT 'patch-only' CHECK (mode IN ('patch-only','accepting-capabilities')),
  last_major_tag     TEXT NOT NULL DEFAULT '',
  deploy_hold        INTEGER NOT NULL DEFAULT 0,
  release_hold       INTEGER NOT NULL DEFAULT 0,
  hold_reason        TEXT NOT NULL DEFAULT '',
  prompt_approval_id TEXT NOT NULL DEFAULT '',
  updated_by         TEXT NOT NULL DEFAULT '',
  updated_at         TEXT NOT NULL
)`,
			`INSERT INTO hub_release_train_v4 (hub_repo_id, mode, last_major_tag, deploy_hold, release_hold, hold_reason, prompt_approval_id, updated_by, updated_at)
SELECT hub_repo_id, mode, last_major_tag, deploy_hold, release_hold, hold_reason, prompt_approval_id, updated_by, updated_at FROM hub_release_train`,
			`DROP TABLE hub_release_train`,
			`ALTER TABLE hub_release_train_v4 RENAME TO hub_release_train`,
		},
		postgres: []string{
			`ALTER TABLE hub_release_train ALTER COLUMN mode SET DEFAULT 'patch-only'`,
		},
		statements: []string{
			`CREATE TABLE hub_pr_sync_state (
  hub_repo_id       TEXT NOT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  pr_number         INTEGER NOT NULL,
  head_sha          TEXT NOT NULL,
  base_sha          TEXT NOT NULL,
  status            TEXT NOT NULL CHECK (status IN ('synced','conflict','failed')),
  error_message     TEXT NOT NULL DEFAULT '',
  conflict_notified TEXT NOT NULL DEFAULT '',
  last_attempt_at   TEXT NOT NULL,
  last_synced_at    TEXT,
  PRIMARY KEY (hub_repo_id, pr_number)
)`,
		},
	},
	// v5: practical security hygiene (appsec-review-and-cve-triage). The
	// published design names this migration v7; it is appended at the next
	// contiguous integer because main ends at v4. Versions follow the next
	// contiguous integer, so a sibling that lands first simply takes v5 and this
	// one moves up on rebase. The tables carry no FK to hub_repos so the
	// standalone SQLite security store reuses the same queries.
	{version: 5, statements: []string{
		`CREATE TABLE hub_security_findings (
  finding_id         TEXT PRIMARY KEY,
  hub_repo_id        TEXT NOT NULL,
  fingerprint        TEXT NOT NULL,
  kind               TEXT CHECK (kind IN ('cve','secret_leak','sast','appsec_audit')),
  source             TEXT NOT NULL DEFAULT '',
  external_id        TEXT NOT NULL DEFAULT '',
  severity           TEXT CHECK (severity IN ('critical','high','medium','low','info')),
  status             TEXT CHECK (status IN ('open','triaged','pr_linked','fixed','dismissed','contained')),
  title              TEXT NOT NULL DEFAULT '',
  advisory_id        TEXT NOT NULL DEFAULT '',
  package_name       TEXT NOT NULL DEFAULT '',
  ecosystem          TEXT NOT NULL DEFAULT '',
  installed_version  TEXT NOT NULL DEFAULT '',
  fixed_version      TEXT NOT NULL DEFAULT '',
  file_path          TEXT NOT NULL DEFAULT '',
  line_number        INTEGER NOT NULL DEFAULT 0,
  commit_sha         TEXT NOT NULL DEFAULT '',
  rule_id            TEXT NOT NULL DEFAULT '',
  secret_type        TEXT NOT NULL DEFAULT '',
  bead_id            TEXT NOT NULL DEFAULT '',
  pr_number          INTEGER NOT NULL DEFAULT 0,
  rotation_id        TEXT NOT NULL DEFAULT '',
  occurrence_count   INTEGER NOT NULL DEFAULT 1,
  first_seen_at      TEXT NOT NULL,
  last_seen_at       TEXT NOT NULL,
  resolved_at        TEXT,
  detail_json        TEXT NOT NULL DEFAULT '{}',
  UNIQUE (hub_repo_id, fingerprint)
)`,
		`CREATE INDEX idx_hub_security_findings_triage
  ON hub_security_findings (hub_repo_id, status, severity, last_seen_at DESC)`,
		`CREATE INDEX idx_hub_security_findings_kind
  ON hub_security_findings (hub_repo_id, kind, status)`,
		`CREATE INDEX idx_hub_security_findings_seen
  ON hub_security_findings (last_seen_at)`,
		`CREATE TABLE hub_security_rotations (
  rotation_id    TEXT PRIMARY KEY,
  hub_repo_id    TEXT NOT NULL,
  rule_name      TEXT NOT NULL,
  trigger_kind   TEXT CHECK (trigger_kind IN ('secret_leak','scheduled','manual')),
  finding_id     TEXT NOT NULL DEFAULT '',
  approval_id    TEXT NOT NULL DEFAULT '',
  backend        TEXT CHECK (backend IN ('vault_lease_revoke','vault_approle','vault_kv_v2','adapter')),
  target_ref     TEXT NOT NULL DEFAULT '',
  status         TEXT CHECK (status IN ('pending_approval','running','succeeded','failed','rejected','cooldown_blocked')),
  verify_passed  INTEGER,
  actor          TEXT NOT NULL DEFAULT '',
  error_message  TEXT NOT NULL DEFAULT '',
  started_at     TEXT NOT NULL,
  completed_at   TEXT,
  detail_json    TEXT NOT NULL DEFAULT '{}'
)`,
		`CREATE INDEX idx_hub_security_rotations_rule
  ON hub_security_rotations (hub_repo_id, rule_name, started_at DESC)`,
		`CREATE INDEX idx_hub_security_rotations_status
  ON hub_security_rotations (hub_repo_id, status, started_at DESC)`,
		`CREATE TABLE hub_security_audits (
  audit_id             TEXT PRIMARY KEY,
  hub_repo_id          TEXT NOT NULL,
  head_sha             TEXT NOT NULL DEFAULT '',
  trigger_kind         TEXT CHECK (trigger_kind IN ('scheduled','manual')),
  bead_id              TEXT NOT NULL DEFAULT '',
  status               TEXT CHECK (status IN ('scheduled','completed','skipped','failed')),
  matched_paths_count  INTEGER NOT NULL DEFAULT 0,
  findings_count       INTEGER NOT NULL DEFAULT 0,
  started_at           TEXT NOT NULL,
  completed_at         TEXT,
  summary              TEXT NOT NULL DEFAULT ''
)`,
		`CREATE INDEX idx_hub_security_audits_repo
  ON hub_security_audits (hub_repo_id, started_at DESC)`,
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
	stmts := append([]string(nil), m.statements...)
	if d.postgres {
		stmts = append(stmts, m.postgres...)
	} else {
		stmts = append(stmts, m.sqlite...)
	}
	for _, stmt := range stmts {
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
