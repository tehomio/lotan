package hubstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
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
	{
		version: 5,
		// Rolling-24h budget ledger for the supervisor's governed mutations.
		// scope_key is hub_repo_id for hub repos (hub_repo_id non-NULL, so the
		// FK cascades on DeleteRepo) and "client:<id>" for standalone clients
		// (hub_repo_id SQL NULL, which the FK permits on both dialects).
		statements: []string{
			`CREATE TABLE hub_supervisor_budgets (
  entry_id       TEXT PRIMARY KEY,
  scope_key      TEXT NOT NULL,
  hub_repo_id    TEXT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  action         TEXT NOT NULL CHECK (action IN ('fix_bead', 'clear_exhausted', 'kill_pane', 'lease_abort')),
  target_key     TEXT NOT NULL,
  actor_role     TEXT NOT NULL DEFAULT '',
  actor_name     TEXT NOT NULL DEFAULT '',
  dedup_key      TEXT NOT NULL DEFAULT '',
  linked_bead_id TEXT NOT NULL DEFAULT '',
  fixes_bead_id  TEXT NOT NULL DEFAULT '',
  created_at     TEXT NOT NULL
)`,
			`CREATE INDEX idx_hub_supervisor_budgets_window
  ON hub_supervisor_budgets (scope_key, action, target_key, created_at)`,
			`CREATE INDEX idx_hub_supervisor_budgets_dedup
  ON hub_supervisor_budgets (scope_key, dedup_key)
  WHERE dedup_key <> ''`,
		},
	},
	{
		version: 6,
		// hub_release_prs tracks the Release Please PR lifecycle per
		// (hub_repo_id, pr_number). Purely additive; shared DDL.
		statements: []string{
			`CREATE TABLE hub_release_prs (
  hub_repo_id        TEXT NOT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  pr_number          INTEGER NOT NULL,
  head_ref           TEXT NOT NULL,
  base_ref           TEXT NOT NULL DEFAULT 'main',
  component          TEXT NOT NULL DEFAULT '',
  version            TEXT NOT NULL DEFAULT '',
  bump_kind          TEXT NOT NULL DEFAULT 'major' CHECK (bump_kind IN ('patch','minor','major')),
  title              TEXT NOT NULL DEFAULT '',
  url                TEXT NOT NULL DEFAULT '',
  head_sha           TEXT NOT NULL DEFAULT '',
  base_sha           TEXT NOT NULL DEFAULT '',
  state              TEXT NOT NULL CHECK (state IN (
                       'discovered','syncing','nudged','awaiting_ci',
                       'awaiting_approval','merging','verifying_release',
                       'released','failed','held'
                     )),
  ci_state           TEXT NOT NULL DEFAULT '',
  mergeable          TEXT NOT NULL DEFAULT '',
  merge_state_status TEXT NOT NULL DEFAULT '',
  first_seen_at      TEXT NOT NULL,
  nudge_sha          TEXT NOT NULL DEFAULT '',
  nudged_at          TEXT,
  sync_pair          TEXT NOT NULL DEFAULT '',
  sync_attempts      INTEGER NOT NULL DEFAULT 0,
  last_sync_at       TEXT,
  approval_id        TEXT NOT NULL DEFAULT '',
  merge_sha          TEXT NOT NULL DEFAULT '',
  merged_at          TEXT,
  release_run_id     TEXT NOT NULL DEFAULT '',
  release_run_url    TEXT NOT NULL DEFAULT '',
  release_tag        TEXT NOT NULL DEFAULT '',
  last_error         TEXT NOT NULL DEFAULT '',
  updated_at         TEXT NOT NULL,
  PRIMARY KEY (hub_repo_id, pr_number)
)`,
			`CREATE INDEX idx_hub_release_prs_state ON hub_release_prs (state, updated_at)`,
		},
	},
	{
		version: 7,
		// Closed-loop QA: deploy soaks, defects, defect events and retros.
		statements: []string{
			`CREATE TABLE hub_deploy_soaks (
  soak_id          TEXT PRIMARY KEY,
  hub_repo_id      TEXT NOT NULL,
  adapter          TEXT NOT NULL,
  deploy_bead_id   TEXT NOT NULL DEFAULT '',
  deploy_sha       TEXT NOT NULL,
  previous_sha     TEXT NOT NULL DEFAULT '',
  status           TEXT NOT NULL CHECK (status IN ('verifying','soaking','healthy','rolled_back','rollback_failed')),
  error_count      INTEGER NOT NULL DEFAULT 0,
  error_threshold  INTEGER NOT NULL DEFAULT 1,
  started_at       TEXT NOT NULL,
  soak_ends_at     TEXT NOT NULL,
  completed_at     TEXT,
  rollback_reason  TEXT NOT NULL DEFAULT '',
  detail_json      TEXT NOT NULL DEFAULT '{}'
)`,
			`CREATE INDEX idx_hub_deploy_soaks_repo_status ON hub_deploy_soaks (hub_repo_id, status, started_at DESC)`,
			`CREATE INDEX idx_hub_deploy_soaks_repo_sha ON hub_deploy_soaks (hub_repo_id, deploy_sha)`,
			`CREATE TABLE hub_defects (
  defect_id           TEXT PRIMARY KEY,
  hub_repo_id         TEXT NOT NULL,
  fingerprint         TEXT NOT NULL,
  source_kind         TEXT NOT NULL,
  service             TEXT NOT NULL DEFAULT '',
  severity            TEXT NOT NULL CHECK (severity IN ('p0','p1','p2','p3','p4')),
  status              TEXT NOT NULL CHECK (status IN ('open','remediating','fixed','soaking','resolved','unreproducible','oscillating','suppressed')),
  title               TEXT NOT NULL,
  bead_id             TEXT NOT NULL DEFAULT '',
  soak_id             TEXT NOT NULL DEFAULT '',
  deploy_sha          TEXT NOT NULL DEFAULT '',
  fix_pr_number       INTEGER NOT NULL DEFAULT 0,
  fix_deploy_sha      TEXT NOT NULL DEFAULT '',
  fix_attempts        INTEGER NOT NULL DEFAULT 0,
  recurrence_count    INTEGER NOT NULL DEFAULT 0,
  occurrence_count    INTEGER NOT NULL DEFAULT 1,
  origin_epic         TEXT NOT NULL DEFAULT '',
  origin_bead         TEXT NOT NULL DEFAULT '',
  origin_commit       TEXT NOT NULL DEFAULT '',
  origin_confidence   TEXT NOT NULL DEFAULT 'correlated' CHECK (origin_confidence IN ('immediate','correlated','confirmed','legacy-unattributed')),
  escape_class        TEXT NOT NULL DEFAULT '',
  first_seen_at       TEXT NOT NULL,
  last_seen_at        TEXT NOT NULL,
  resolved_at         TEXT,
  evidence_json       TEXT NOT NULL DEFAULT '{}',
  UNIQUE (hub_repo_id, fingerprint)
)`,
			`CREATE INDEX idx_hub_defects_repo_status ON hub_defects (hub_repo_id, status, last_seen_at DESC)`,
			`CREATE INDEX idx_hub_defects_origin_epic ON hub_defects (hub_repo_id, origin_epic)`,
			`CREATE TABLE hub_defect_events (
  event_id        TEXT PRIMARY KEY,
  defect_id       TEXT NOT NULL,
  hub_repo_id     TEXT NOT NULL,
  source          TEXT NOT NULL,
  source_kind     TEXT NOT NULL,
  fingerprint     TEXT NOT NULL,
  deploy_sha      TEXT NOT NULL DEFAULT '',
  soak_id         TEXT NOT NULL DEFAULT '',
  severity        TEXT NOT NULL,
  occurred_at     TEXT NOT NULL,
  ingested_at     TEXT NOT NULL,
  payload_json    TEXT NOT NULL DEFAULT '{}'
)`,
			`CREATE INDEX idx_hub_defect_events_repo_time ON hub_defect_events (hub_repo_id, ingested_at DESC)`,
			`CREATE INDEX idx_hub_defect_events_defect ON hub_defect_events (defect_id, ingested_at DESC)`,
			`CREATE TABLE hub_defect_retros (
  retro_id          TEXT PRIMARY KEY,
  defect_id         TEXT NOT NULL,
  hub_repo_id       TEXT NOT NULL,
  origin_epic       TEXT NOT NULL DEFAULT '',
  escape_stage      TEXT NOT NULL CHECK (escape_stage IN ('spec-gap','over-mocked-test','qa-probe-missed','review-missed','soak-missed','env-drift','unknown')),
  escape_class      TEXT NOT NULL DEFAULT '',
  summary           TEXT NOT NULL,
  siblings_found    INTEGER NOT NULL DEFAULT 0,
  siblings_filed    INTEGER NOT NULL DEFAULT 0,
  tier2_eligible    INTEGER NOT NULL DEFAULT 0,
  tier2_bead_id     TEXT NOT NULL DEFAULT '',
  created_at        TEXT NOT NULL,
  report_json       TEXT NOT NULL DEFAULT '{}'
)`,
			`CREATE INDEX idx_hub_defect_retros_repo_epic ON hub_defect_retros (hub_repo_id, origin_epic, created_at DESC)`,
			`CREATE INDEX idx_hub_defect_retros_class ON hub_defect_retros (hub_repo_id, escape_class, created_at DESC)`,
		},
	},
	{
		// A completing lease saves the worker's report so the hub can re-apply
		// it after a tracker outage or restart.
		version: 8,
		statements: []string{
			`ALTER TABLE hub_leases ADD COLUMN report_outcome TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE hub_leases ADD COLUMN report_detail TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		version: 9,
		// Agentic release pipeline: release plans, RC qualifications, and
		// ringed promotions.
		statements: []string{
			`CREATE TABLE hub_release_plans (
  plan_id                   TEXT PRIMARY KEY,
  hub_repo_id               TEXT NOT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  archetype                 TEXT NOT NULL CHECK (archetype IN ('versioned-artifact','staged-monorepo','continuous-gitops')),
  component                 TEXT NOT NULL DEFAULT '',
  train_kind                TEXT NOT NULL CHECK (train_kind IN ('patch','batchable','solo')),
  state                     TEXT NOT NULL CHECK (state IN (
                              'draft','awaiting_plan_approval','active','qualifying',
                              'awaiting_promotion_approval','promoting','soaking',
                              'released','frozen','needs_human','cancelled'
                            )),
  target_version            TEXT NOT NULL DEFAULT '',
  risk_score                INTEGER NOT NULL DEFAULT 0,
  risk_reasons_json         TEXT NOT NULL DEFAULT '[]',
  items_json                TEXT NOT NULL DEFAULT '[]',
  migration_versions_json   TEXT NOT NULL DEFAULT '[]',
  collision_error           TEXT NOT NULL DEFAULT '',
  requires_plan_approval    INTEGER NOT NULL DEFAULT 0,
  requires_promote_approval INTEGER NOT NULL DEFAULT 0,
  requires_staging          INTEGER NOT NULL DEFAULT 0,
  plan_approval_id          TEXT NOT NULL DEFAULT '',
  promote_approval_id       TEXT NOT NULL DEFAULT '',
  rc_tag                    TEXT NOT NULL DEFAULT '',
  rc_head_sha               TEXT NOT NULL DEFAULT '',
  rc_cycles_used            INTEGER NOT NULL DEFAULT 0,
  max_rc_cycles             INTEGER NOT NULL DEFAULT 2,
  freeze_reason             TEXT NOT NULL DEFAULT '',
  waiting_reason            TEXT NOT NULL DEFAULT '',
  created_by                TEXT NOT NULL DEFAULT '',
  created_at                TEXT NOT NULL,
  updated_at                TEXT NOT NULL
)`,
			`CREATE INDEX idx_hub_release_plans_repo_state ON hub_release_plans (hub_repo_id, state, updated_at DESC)`,
			`CREATE TABLE hub_release_qualifications (
  qual_id                   TEXT PRIMARY KEY,
  hub_repo_id               TEXT NOT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  plan_id                   TEXT NOT NULL DEFAULT '',
  head_sha                  TEXT NOT NULL,
  rc_tag                    TEXT NOT NULL DEFAULT '',
  component                 TEXT NOT NULL DEFAULT '',
  cycle                     INTEGER NOT NULL DEFAULT 1,
  status                    TEXT NOT NULL CHECK (status IN ('queued','running','passed','failed','waived','superseded')),
  layer1_status             TEXT NOT NULL DEFAULT 'pending' CHECK (layer1_status IN ('pending','running','passed','failed','skipped')),
  layer1_duration_ms        INTEGER NOT NULL DEFAULT 0,
  layer2_status             TEXT NOT NULL DEFAULT 'pending' CHECK (layer2_status IN ('pending','running','passed','failed','skipped')),
  layer2_duration_ms        INTEGER NOT NULL DEFAULT 0,
  staging_status            TEXT NOT NULL DEFAULT 'skipped' CHECK (staging_status IN ('pending','running','passed','failed','skipped')),
  golden_tier_a_status      TEXT NOT NULL DEFAULT 'pending' CHECK (golden_tier_a_status IN ('pending','passed','failed','skipped')),
  golden_tier_b_status      TEXT NOT NULL DEFAULT 'skipped' CHECK (golden_tier_b_status IN ('pending','passed','failed','skipped')),
  golden_cost_usd           DOUBLE PRECISION NOT NULL DEFAULT 0,
  attestation_json          TEXT NOT NULL DEFAULT '{}',
  filed_beads_json          TEXT NOT NULL DEFAULT '[]',
  waived_by                 TEXT NOT NULL DEFAULT '',
  waiver_role               TEXT NOT NULL DEFAULT '',
  waiver_reason             TEXT NOT NULL DEFAULT '',
  started_at                TEXT NOT NULL,
  completed_at              TEXT,
  updated_at                TEXT NOT NULL,
  UNIQUE (hub_repo_id, head_sha, component, cycle)
)`,
			`CREATE INDEX idx_hub_release_qual_repo_sha ON hub_release_qualifications (hub_repo_id, head_sha, updated_at DESC)`,
			`CREATE INDEX idx_hub_release_qual_plan ON hub_release_qualifications (plan_id, cycle DESC)`,
			`CREATE TABLE hub_release_promotions (
  promo_id                  TEXT PRIMARY KEY,
  hub_repo_id               TEXT NOT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  plan_id                   TEXT NOT NULL DEFAULT '',
  release_tag               TEXT NOT NULL,
  component                 TEXT NOT NULL DEFAULT '',
  commit_sha                TEXT NOT NULL,
  ring                      TEXT NOT NULL CHECK (ring IN ('ring0_rc','ring0_staging','ring1_prod_soak','ring2_fleet')),
  status                    TEXT NOT NULL CHECK (status IN ('pending','deploying','soaking','healthy','rolled_back','rollback_failed','frozen')),
  soak_id                   TEXT NOT NULL DEFAULT '',
  origin_epic               TEXT NOT NULL DEFAULT '',
  fix_bead_id               TEXT NOT NULL DEFAULT '',
  failure_reason            TEXT NOT NULL DEFAULT '',
  started_at                TEXT NOT NULL,
  completed_at              TEXT,
  updated_at                TEXT NOT NULL
)`,
			`CREATE INDEX idx_hub_release_promo_repo_ring ON hub_release_promotions (hub_repo_id, ring, status, updated_at DESC)`,
		},
	},
	{
		version: 10,
		statements: []string{
			`CREATE TABLE hub_devops_runs (
  hub_repo_id   TEXT NOT NULL,
  run_id        TEXT NOT NULL,
  attempt       INTEGER NOT NULL DEFAULT 1,
  workflow      TEXT NOT NULL,
  branch        TEXT NOT NULL DEFAULT '',
  head_sha      TEXT NOT NULL DEFAULT '',
  event         TEXT NOT NULL DEFAULT '',
  conclusion    TEXT NOT NULL DEFAULT '',
  source        TEXT NOT NULL DEFAULT 'github-actions',
  started_at    TEXT NOT NULL,
  completed_at  TEXT NOT NULL,
  duration_ms   INTEGER NOT NULL DEFAULT 0,
  queue_ms      INTEGER NOT NULL DEFAULT 0,
  cache_hit     INTEGER,
  html_url      TEXT NOT NULL DEFAULT '',
  ingested_at   TEXT NOT NULL,
  PRIMARY KEY (hub_repo_id, run_id, attempt)
)`,
			`CREATE INDEX idx_hub_devops_runs_repo_wf_time ON hub_devops_runs (hub_repo_id, workflow, completed_at DESC)`,
			`CREATE INDEX idx_hub_devops_runs_repo_sha ON hub_devops_runs (hub_repo_id, head_sha)`,
			`CREATE INDEX idx_hub_devops_runs_completed ON hub_devops_runs (completed_at)`,
			`CREATE TABLE hub_devops_jobs (
  hub_repo_id     TEXT NOT NULL,
  run_id          TEXT NOT NULL,
  attempt         INTEGER NOT NULL DEFAULT 1,
  job_id          TEXT NOT NULL,
  job_name        TEXT NOT NULL,
  runner_class    TEXT NOT NULL DEFAULT '',
  conclusion      TEXT NOT NULL DEFAULT '',
  started_at      TEXT NOT NULL,
  completed_at    TEXT NOT NULL,
  queue_ms        INTEGER NOT NULL DEFAULT 0,
  run_ms          INTEGER NOT NULL DEFAULT 0,
  cache_hit       INTEGER,
  slowest_step    TEXT NOT NULL DEFAULT '',
  slowest_step_ms INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (hub_repo_id, run_id, attempt, job_id)
)`,
			`CREATE INDEX idx_hub_devops_jobs_repo_name_time ON hub_devops_jobs (hub_repo_id, job_name, completed_at DESC)`,
			`CREATE INDEX idx_hub_devops_jobs_completed ON hub_devops_jobs (completed_at)`,
			`CREATE TABLE hub_devops_tests (
  hub_repo_id   TEXT NOT NULL,
  run_id        TEXT NOT NULL,
  attempt       INTEGER NOT NULL DEFAULT 1,
  suite         TEXT NOT NULL,
  test_name     TEXT NOT NULL,
  package_name  TEXT NOT NULL DEFAULT '',
  status        TEXT NOT NULL CHECK (status IN ('pass','fail','skip','flaky')),
  duration_ms   INTEGER NOT NULL DEFAULT 0,
  retry_count   INTEGER NOT NULL DEFAULT 0,
  head_sha      TEXT NOT NULL DEFAULT '',
  recorded_at   TEXT NOT NULL,
  PRIMARY KEY (hub_repo_id, run_id, attempt, suite, test_name)
)`,
			`CREATE INDEX idx_hub_devops_tests_repo_suite_time ON hub_devops_tests (hub_repo_id, suite, recorded_at DESC)`,
			`CREATE INDEX idx_hub_devops_tests_repo_name_time ON hub_devops_tests (hub_repo_id, test_name, recorded_at DESC)`,
			`CREATE INDEX idx_hub_devops_tests_recorded ON hub_devops_tests (recorded_at)`,
			`CREATE TABLE hub_devops_regressions (
  regression_id    TEXT PRIMARY KEY,
  hub_repo_id      TEXT NOT NULL,
  fingerprint      TEXT NOT NULL,
  kind             TEXT NOT NULL,
  subject          TEXT NOT NULL,
  status           TEXT NOT NULL CHECK (status IN ('open','resolved','suppressed')),
  severity         TEXT NOT NULL CHECK (severity IN ('warn','critical')),
  first_bad_sha    TEXT NOT NULL DEFAULT '',
  last_good_sha    TEXT NOT NULL DEFAULT '',
  first_bad_run_id TEXT NOT NULL DEFAULT '',
  before_value     REAL NOT NULL DEFAULT 0,
  after_value      REAL NOT NULL DEFAULT 0,
  delta_pct        REAL NOT NULL DEFAULT 0,
  p_value          REAL NOT NULL DEFAULT 1,
  wasted_minutes   REAL NOT NULL DEFAULT 0,
  bead_id          TEXT NOT NULL DEFAULT '',
  detected_at      TEXT NOT NULL,
  last_seen_at     TEXT NOT NULL,
  resolved_at      TEXT,
  detail_json      TEXT NOT NULL DEFAULT '{}',
  UNIQUE (hub_repo_id, fingerprint)
)`,
			`CREATE INDEX idx_hub_devops_regressions_repo_status ON hub_devops_regressions (hub_repo_id, status, detected_at DESC)`,
		},
	},
	// v11: practical security hygiene (appsec-review-and-cve-triage). The
	// published design names this migration v7; it is appended at the next
	// contiguous integer after main's v10. The tables carry no FK to
	// hub_repos so the standalone SQLite security store reuses the same
	// queries.
	{version: 11, statements: []string{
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
	{
		version: 12,
		// Repo-level blanket deploy authorization: one grant row per repo.
		statements: []string{
			`CREATE TABLE hub_deploy_auth (
  hub_repo_id  TEXT PRIMARY KEY REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  grant_id     TEXT NOT NULL,
  granted_by   TEXT NOT NULL,
  granted_at   TEXT NOT NULL,
  expires_at   TEXT,
  no_expiry    INTEGER NOT NULL DEFAULT 0,
  note         TEXT NOT NULL DEFAULT '',
  revoked_by   TEXT NOT NULL DEFAULT '',
  revoked_at   TEXT,
  revoke_note  TEXT NOT NULL DEFAULT ''
)`,
		},
	},
	{
		version: 13,
		// Supervisor release control (design §3, §9, §12): release runs,
		// ordered steps with instance row locks, and nullable
		// hub_release_train.hold_run_id. Version 11 is lotan-rmmq above, and
		// v14 (hub_sessions) may already be applied: the runner applies each
		// version by presence, so v13 applies on a store that has 1-10, 12
		// and 14, and v11 still applies after it.
		statements: []string{
			`CREATE TABLE hub_release_runs (
  run_id          TEXT PRIMARY KEY,
  plan_id         TEXT NOT NULL DEFAULT '',
  hub_repo_id     TEXT NOT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  attempt         INTEGER NOT NULL DEFAULT 1,
  state           TEXT NOT NULL CHECK (state IN (
                    'preparing','merging','qualifying','awaiting_promotion',
                    'releasing','rolling_out','soaking','updating_fleet',
                    'released','rolling_back','fixing','retrying',
                    'needs_human','cancelled'
                  )),
  control_json    TEXT NOT NULL DEFAULT '{}',
  control_digest  TEXT NOT NULL DEFAULT '',
  baseline_json   TEXT NOT NULL DEFAULT '{}',
  soak_json       TEXT NOT NULL DEFAULT '{}',
  created_at      TEXT NOT NULL,
  updated_at      TEXT NOT NULL
)`,
			`CREATE INDEX idx_hub_release_runs_repo_state
  ON hub_release_runs (hub_repo_id, state, updated_at DESC)`,
			`CREATE INDEX idx_hub_release_runs_plan
  ON hub_release_runs (plan_id, updated_at DESC)`,
			`CREATE TABLE hub_release_steps (
  step_id          TEXT PRIMARY KEY,
  run_id           TEXT NOT NULL REFERENCES hub_release_runs(run_id) ON DELETE CASCADE,
  attempt          INTEGER NOT NULL DEFAULT 1,
  seq              INTEGER NOT NULL,
  kind             TEXT NOT NULL,
  target_repo      TEXT NOT NULL DEFAULT '',
  status           TEXT NOT NULL CHECK (status IN (
                     'pending','dispatched','running','waiting',
                     'succeeded','failed','skipped','cancelled'
                   )),
  external_ref     TEXT NOT NULL DEFAULT '',
  detail_json      TEXT NOT NULL DEFAULT '{}',
  lock_holder      TEXT NOT NULL DEFAULT '',
  lock_expires_at  TEXT,
  created_at       TEXT NOT NULL,
  updated_at       TEXT NOT NULL,
  UNIQUE (run_id, attempt, seq)
)`,
			`CREATE INDEX idx_hub_release_steps_run_attempt
  ON hub_release_steps (run_id, attempt, seq)`,
			`ALTER TABLE hub_release_train ADD COLUMN hold_run_id TEXT`,
		},
	},
	{
		// v14, not v13: v11 is lotan-rmmq and v13 is lotan-cxpa7's release
		// control above. The runner applies each version by presence, so a
		// store that reached v14 first still takes v11 and v13 when they land.
		version: 14,
		// Browser sign-in sessions. The cookie secret is stored only as a
		// SHA-256 hash (session_hash); session_id is a separate, non-secret
		// identifier used to list and revoke. The role is fixed per session
		// and the lifetimes are chosen by the caller, so nothing here encodes
		// a default. actor_subject carries the identity provider's subject on
		// audit rows written for people.
		statements: []string{
			`CREATE TABLE hub_sessions (
  session_id          TEXT PRIMARY KEY,
  session_hash        TEXT NOT NULL UNIQUE,
  subject             TEXT NOT NULL,
  username            TEXT NOT NULL,
  role                TEXT NOT NULL CHECK (role IN ('viewer','operator','admin')),
  host                TEXT NOT NULL,
  auth_time           TEXT NOT NULL,
  created_at          TEXT NOT NULL,
  last_seen_at        TEXT NOT NULL,
  idle_timeout_ms     BIGINT NOT NULL,
  idle_expires_at     TEXT NOT NULL,
  absolute_expires_at TEXT NOT NULL,
  revoked_at          TEXT
)`,
			`CREATE INDEX idx_hub_sessions_subject ON hub_sessions (subject)`,
			`ALTER TABLE hub_action_audit ADD COLUMN actor_subject TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		// v15: the incident ledger behind the incident response watcher.
		// None of these tables has a foreign key to hub_repos, so a
		// standalone watcher reuses the schema without seeding hub_repos;
		// DeleteRepo removes the rows by hub_repo_id instead. Events and
		// actions cascade from their incident. deadline_at on actions marks
		// when a dispatched remediation is abandoned: a row still dispatched
		// past it reconciles to aborted rather than being retried.
		version: 15,
		statements: []string{
			`CREATE TABLE hub_incidents (
  incident_id          TEXT PRIMARY KEY,
  hub_repo_id          TEXT NOT NULL,
  fingerprint          TEXT NOT NULL,
  parent_incident_id   TEXT NOT NULL DEFAULT '',
  source               TEXT NOT NULL,
  source_kind          TEXT NOT NULL CHECK (source_kind IN ('probe','webhook','poll','manual','self')),
  service              TEXT NOT NULL DEFAULT '',
  check_name           TEXT NOT NULL DEFAULT '',
  severity             TEXT NOT NULL CHECK (severity IN ('sev1','sev2','sev3','info')),
  status               TEXT NOT NULL CHECK (status IN ('open','triaging','awaiting_approval','remediating','resolved','suppressed','escalated')),
  title                TEXT NOT NULL,
  summary              TEXT NOT NULL DEFAULT '',
  diagnosis            TEXT NOT NULL DEFAULT '',
  runbook_ref          TEXT NOT NULL DEFAULT '',
  bead_id              TEXT NOT NULL DEFAULT '',
  postmortem_bead_id   TEXT NOT NULL DEFAULT '',
  approval_id          TEXT NOT NULL DEFAULT '',
  escalation_key       TEXT NOT NULL DEFAULT '',
  occurrence_count     INTEGER NOT NULL DEFAULT 1,
  resolved_count       INTEGER NOT NULL DEFAULT 0,
  remediation_attempts INTEGER NOT NULL DEFAULT 0,
  circuit_open_until   TEXT,
  suppressed_by        TEXT NOT NULL DEFAULT '',
  first_seen_at        TEXT NOT NULL,
  last_seen_at         TEXT NOT NULL,
  resolved_at          TEXT,
  updated_at           TEXT NOT NULL,
  evidence_json        TEXT NOT NULL DEFAULT '{}',
  UNIQUE (hub_repo_id, fingerprint)
)`,
			`CREATE INDEX idx_hub_incidents_repo_status ON hub_incidents (hub_repo_id, status, last_seen_at DESC)`,
			`CREATE INDEX idx_hub_incidents_parent ON hub_incidents (parent_incident_id) WHERE parent_incident_id <> ''`,
			`CREATE INDEX idx_hub_incidents_seen ON hub_incidents (last_seen_at)`,
			`CREATE TABLE hub_incident_events (
  event_id    TEXT PRIMARY KEY,
  incident_id TEXT NOT NULL REFERENCES hub_incidents(incident_id) ON DELETE CASCADE,
  hub_repo_id TEXT NOT NULL,
  kind        TEXT NOT NULL CHECK (kind IN (
                'detected','recurred','suppressed','correlated','change_correlated','triaged',
                'approval_requested','approval_decided',
                'remediation_dispatched','remediation_succeeded','remediation_failed',
                'circuit_tripped','escalated','bead_linked','postmortem_requested',
                'resolved','reopened','comment'
              )),
  actor       TEXT NOT NULL DEFAULT '',
  summary     TEXT NOT NULL DEFAULT '',
  detail_json TEXT NOT NULL DEFAULT '{}',
  occurred_at TEXT NOT NULL
)`,
			`CREATE INDEX idx_hub_incident_events_incident ON hub_incident_events (incident_id, occurred_at DESC)`,
			`CREATE INDEX idx_hub_incident_events_repo_time ON hub_incident_events (hub_repo_id, occurred_at DESC)`,
			`CREATE TABLE hub_incident_checks (
  check_run_id         TEXT PRIMARY KEY,
  hub_repo_id          TEXT NOT NULL,
  check_name           TEXT NOT NULL,
  plugin               TEXT NOT NULL,
  runner_client_id     TEXT NOT NULL DEFAULT '',
  status               TEXT NOT NULL CHECK (status IN ('ok','degraded','failing','suppressed','error','timeout')),
  severity             TEXT NOT NULL DEFAULT 'info' CHECK (severity IN ('sev1','sev2','sev3','info')),
  consecutive_failures INTEGER NOT NULL DEFAULT 0,
  suppressed_by        TEXT NOT NULL DEFAULT '',
  incident_id          TEXT NOT NULL DEFAULT '',
  duration_ms          INTEGER NOT NULL DEFAULT 0,
  summary              TEXT NOT NULL DEFAULT '',
  evidence_json        TEXT NOT NULL DEFAULT '{}',
  checked_at           TEXT NOT NULL
)`,
			`CREATE INDEX idx_hub_incident_checks_repo_name ON hub_incident_checks (hub_repo_id, check_name, checked_at DESC)`,
			`CREATE INDEX idx_hub_incident_checks_time ON hub_incident_checks (checked_at)`,
			`CREATE TABLE hub_incident_actions (
  action_id        TEXT PRIMARY KEY,
  incident_id      TEXT NOT NULL REFERENCES hub_incidents(incident_id) ON DELETE CASCADE,
  hub_repo_id      TEXT NOT NULL,
  playbook         TEXT NOT NULL,
  plugin           TEXT NOT NULL,
  target_ref       TEXT NOT NULL DEFAULT '',
  tier             INTEGER NOT NULL CHECK (tier IN (0, 1, 2)),
  status           TEXT NOT NULL CHECK (status IN (
                     'pending_approval','approved','rejected','dispatched',
                     'succeeded','failed','suppressed','cooldown_blocked',
                     'circuit_open','aborted'
                   )),
  approval_id      TEXT NOT NULL DEFAULT '',
  job_id           TEXT NOT NULL DEFAULT '',
  runner_client_id TEXT NOT NULL DEFAULT '',
  pre_check_ok     INTEGER,
  post_verify_ok   INTEGER,
  actor            TEXT NOT NULL DEFAULT '',
  error_message    TEXT NOT NULL DEFAULT '',
  params_json      TEXT NOT NULL DEFAULT '{}',
  result_json      TEXT NOT NULL DEFAULT '{}',
  started_at       TEXT NOT NULL,
  deadline_at      TEXT,
  completed_at     TEXT
)`,
			`CREATE INDEX idx_hub_incident_actions_incident ON hub_incident_actions (incident_id, started_at DESC)`,
			`CREATE INDEX idx_hub_incident_actions_playbook ON hub_incident_actions (hub_repo_id, playbook, target_ref, started_at DESC)`,
			`CREATE INDEX idx_hub_incident_actions_approval ON hub_incident_actions (approval_id) WHERE approval_id <> ''`,
			`CREATE TABLE hub_notification_log (
  notification_id TEXT PRIMARY KEY,
  hub_repo_id     TEXT NOT NULL DEFAULT '',
  notifier        TEXT NOT NULL,
  event_kind      TEXT NOT NULL CHECK (event_kind IN (
                    'incident_opened','incident_resolved','incident_escalated',
                    'approval_pending','escalation_needs_decision','postmortem_due','digest'
                  )),
  dedup_key       TEXT NOT NULL,
  severity        TEXT NOT NULL CHECK (severity IN ('sev1','sev2','sev3','info')),
  status          TEXT NOT NULL CHECK (status IN ('pending','held_quiet','sent','failed','suppressed')),
  attempts        INTEGER NOT NULL DEFAULT 0,
  last_error      TEXT NOT NULL DEFAULT '',
  payload_json    TEXT NOT NULL DEFAULT '{}',
  hold_until      TEXT,
  created_at      TEXT NOT NULL,
  sent_at         TEXT
)`,
			`CREATE INDEX idx_hub_notification_log_dedup ON hub_notification_log (notifier, dedup_key, created_at DESC)`,
			`CREATE INDEX idx_hub_notification_log_queue ON hub_notification_log (status, hold_until, created_at)`,
			`CREATE INDEX idx_hub_notification_log_repo ON hub_notification_log (hub_repo_id, created_at DESC)`,
		},
	},
	{
		// v16, not v15: v15 is lotan-8hcu0 (hub_incidents). The runner applies
		// each version by presence, so a store that reaches v16 first still
		// takes v15 when it lands.
		version: 16,
		// Widen hub_vault_leases primary key from (lease_id) to
		// (lease_id, token_accessor) so rotated per-lease Vault tokens can
		// overlap safely and all unrevoked accessors are revoked on lease end.
		// SQLite cannot alter a primary key in place, so the table is rebuilt
		// with every row copied verbatim (nothing references hub_vault_leases).
		// Rollback note: rolling back to a v14 binary against a v16 database is
		// schema-safe (all v14 queries remain valid), but if a lease already
		// holds multiple rotated accessors, a v14 binary's RevokeLease revokes
		// only the single row returned by GetVaultLease and then stamps all
		// rows for the lease, which can leave one non-renewable accessor live
		// until lease_token_ttl (bounded by TTL).
		sqlite: []string{
			`CREATE TABLE hub_vault_leases_v16 (
  lease_id       TEXT NOT NULL REFERENCES hub_leases(lease_id) ON DELETE CASCADE,
  token_accessor TEXT NOT NULL,
  policy_name    TEXT NOT NULL,
  minted_at      TEXT NOT NULL,
  expires_at     TEXT NOT NULL,
  revoked_at     TEXT,
  PRIMARY KEY (lease_id, token_accessor)
)`,
			`INSERT INTO hub_vault_leases_v16 (lease_id, token_accessor, policy_name, minted_at, expires_at, revoked_at)
SELECT lease_id, token_accessor, policy_name, minted_at, expires_at, revoked_at FROM hub_vault_leases`,
			`DROP TABLE hub_vault_leases`,
			`ALTER TABLE hub_vault_leases_v16 RENAME TO hub_vault_leases`,
		},
		postgres: []string{
			`ALTER TABLE hub_vault_leases DROP CONSTRAINT hub_vault_leases_pkey`,
			`ALTER TABLE hub_vault_leases ADD PRIMARY KEY (lease_id, token_accessor)`,
		},
	},
}

// LatestSchemaVersion returns the highest migration version defined by hubstore.
func LatestSchemaVersion() int {
	maxVer := 0
	for _, m := range migrations {
		if m.version > maxVer {
			maxVer = m.version
		}
	}
	return maxVer
}

// SchemaVersions returns every registered migration version, ascending. The
// versions need not be contiguous.
func SchemaVersions() []int {
	vers := make([]int, 0, len(migrations))
	for _, m := range migrations {
		vers = append(vers, m.version)
	}
	slices.Sort(vers)
	return vers
}

// MigrateTo applies pending migrations up to and including maxVersion on the
// configured database. It is used by forward-upgrade tests to seed a schema at
// v(N-1) before starting an RC server.
func MigrateTo(ctx context.Context, cfg Config, maxVersion int) error {
	db, d, err := openDB(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	return migrateUpTo(ctx, db, d, maxVersion, time.Now())
}

// migrate applies every migration not yet recorded in schema_migrations, each
// in its own transaction. It is idempotent: a fully migrated store is a no-op.
func migrate(ctx context.Context, db *sql.DB, d dialect, now time.Time) error {
	return migrateUpTo(ctx, db, d, LatestSchemaVersion(), now)
}

// migrationLockKey is the Postgres session-level advisory lock key that
// serializes hubstore migrations across processes: replicas starting at the
// same moment on a fresh database would otherwise race creating
// schema_migrations and applying the same version (lotan-71za). It is an
// arbitrary but fixed value ("lotanmig" as ASCII bytes); never change it, or an
// old and a new binary migrating together would not exclude each other.
const migrationLockKey int64 = 0x6c6f74616e6d6967

// migrationExecer is what a migration runs on: a pooled *sql.DB or, on
// Postgres, the one *sql.Conn holding the migration lock.
type migrationExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

func migrateUpTo(ctx context.Context, db *sql.DB, d dialect, maxVersion int, now time.Time) (err error) {
	var ex migrationExecer = db
	if d.postgres {
		conn, unlock, lerr := lockMigrations(ctx, db)
		if lerr != nil {
			return lerr
		}
		defer func() { err = errors.Join(err, unlock()) }()
		ex = conn
	}
	if _, err := ex.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		return fmt.Errorf("hubstore: create schema_migrations: %w", err)
	}
	for _, m := range migrations {
		if m.version > maxVersion {
			continue
		}
		if err := applyMigration(ctx, ex, d, m, now); err != nil {
			return fmt.Errorf("hubstore: migration v%d: %w", m.version, err)
		}
	}
	return nil
}

// lockMigrations takes the Postgres migration advisory lock on a dedicated
// connection, so the lock and its release hit the same session. The returned
// unlock releases it and hands the connection back to the pool; when the
// release fails the connection is discarded instead, which ends the session
// and with it the lock.
func lockMigrations(ctx context.Context, db *sql.DB) (*sql.Conn, func() error, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("hubstore: migration lock connection: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, migrationLockKey); err != nil {
		discardConn(conn)
		return nil, nil, fmt.Errorf("hubstore: take migration lock: %w", err)
	}
	unlock := func() error {
		// The release runs even when ctx is already canceled.
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		var released bool
		if err := conn.QueryRowContext(uctx, `SELECT pg_advisory_unlock($1)`, migrationLockKey).Scan(&released); err != nil || !released {
			discardConn(conn)
			if err == nil {
				err = errors.New("lock not held")
			}
			return fmt.Errorf("hubstore: release migration lock: %w", err)
		}
		return conn.Close()
	}
	return conn, unlock, nil
}

// discardConn closes conn's underlying session rather than returning it to the
// pool, so a session-level advisory lock it may hold goes with it.
func discardConn(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}

func applyMigration(ctx context.Context, db migrationExecer, d dialect, m migration, now time.Time) (err error) {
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
