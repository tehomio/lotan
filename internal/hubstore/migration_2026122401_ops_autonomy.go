package hubstore

func init() {
	registerMigration(migration{
		version: 2026122401,
		statements: []string{
			`ALTER TABLE hub_drains ADD COLUMN hold_closeout INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE hub_drains ADD COLUMN hold_reason TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE hub_drains ADD COLUMN held_by TEXT NOT NULL DEFAULT ''`,
			`CREATE TABLE hub_locks (
  lock_key    TEXT PRIMARY KEY,
  owner_kind  TEXT NOT NULL CHECK (owner_kind IN ('lease', 'deploy')),
  owner_id    TEXT NOT NULL,
  hub_repo_id TEXT NOT NULL DEFAULT '',
  acquired_at TEXT NOT NULL,
  expires_at  TEXT NOT NULL
)`,
			`CREATE INDEX idx_hub_locks_expires ON hub_locks (expires_at)`,
			`CREATE INDEX idx_hub_locks_owner ON hub_locks (owner_kind, owner_id)`,
		},
	})
}
