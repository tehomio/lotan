# Design: Closed-Loop QA Breaker & Automated Escaped-Defect Remediation (`closed-loop-qa-escaped-defects`)

## 1. Architectural Route Comparisons

### 1.1 Defect Control Plane: Dedicated `DefectsFlow` + `internal/defects` Core (Unified with `AlertsFlow`)
- **Recommended (Route A):** Introduce pure-Go `internal/defects` (zero new third-party dependencies) owning canonical `lotan.defect.event/v1`, 8 native vendor mappers, ingest-time secret+PII redaction, deterministic fingerprinting, 4 hard circuit breakers, `lotan.defect.evidence/v1`, `lotan.defect.retro/v1`, and Tier-2 guardrail eligibility. Host a dedicated deterministic `DefectsFlow` (`internal/supervisorflows/defects.go`, built-in supervisor plugin #9 `"defects"`, verb `defects`) in both `lotan-server` (`[flows.defects] enabled = true`, default `false`) and standalone `lotan supervisor run` (`[supervisor.defects]`). Unify Grafana/Alertmanager webhooks with `AlertsFlow`: `POST /api/v1/defects/ingest/{source}` accepts all mappers natively, AND `Host.IngestAlertWebhook` (`internal/hubsupervisor/host.go:258`) routes Grafana/Alertmanager deliveries from `POST /api/v1/alerts/webhook/{source}` (`internal/hubserver/alerts_webhook.go:70`) exclusively to `DefectsFlow.IngestEvent` (skipping `AlertsFlow.IngestMessages` for defect-managed repos, while `DefectsFlow` still deduplicates against any pre-existing `alert-fp:<key>` open beads) so zero duplicate beads are ever filed.
- **Rejected (Route B — Extend `AlertsFlow` in place):** `AlertsFlow` (`internal/supervisorflows/alerts.go:118`) is already 1,205 lines handling Discord MCP/HTTP feeds, watermarks, and recurring-noise comments. Folding Sentry/OTel/Loki/k8s/`git revert` mappers, deploy soak windows, autonomous rollback, 4 circuit breakers, `caused-by` attribution, and escape retros into `AlertsFlow` would break cohesion. *Preferable only if* soak windows, auto-rollback, and escape retros did not exist.
- **Rejected (Route C — Stateless webhook handlers without a flow):** Cannot advance soak-window expiry (`soaking -> healthy`), poll inbound `git revert` signals, recover from storm cooldowns, or emit post-deploy retro wakes.

### 1.2 Lotan Host Self-Rollback Snapshot Mechanics (`internal/update`) & `reconcileIfBehind`
- **Verified Hazard:** `update.swap` (`internal/update/update.go:195-290`) atomically replaces `lotan-server`, sibling `lotan`, and `exe` in place, then invokes `exe update --assets-only` (`reconcileTargets`, line 167). `reconcileIfBehind` (`internal/update/record.go:343-356`) deliberately refuses downgrades when `Compare(recorded, cur) >= 0`, and `ReleaseWatch.check()` (`internal/update/watch.go:216-243`) upgrades whenever GitHub lists `newest.Version > cur`. A naive binary-only restore would leave user assets at the broken version and re-upgrade into the broken release on the next poll.
- **Recommended (Route A — Pre-Upgrade XDG Snapshot + `recordAlways` Asset Restore + Bad-Version Hold Pin):**
  1. Before `update.swap` renames anything, `update.CaptureSnapshot` creates `$XDG_STATE_HOME/lotan/rollback/snapshots/<UTC-ts>-<version>/` (`0700` dir, `0600` files, retaining `rollback_keep_snapshots = 3`): copies prior `exe` (and `lotan-server` beside it if present), copies `$XDG_STATE_HOME/lotan/reconciled/*.json` (`RecordDir()`, `internal/update/record.go:78`), records SHA-256 checksums of binaries and managed user assets in `manifest.json` (`lotan.rollback.snapshot/v1`), and fsyncs before swap.
  2. Post-swap health & optional soak gate (`internal/update/health.go`): verifies `exe --version == target`, `exe verify --user`, and server `/healthz` (when `lotan-server` updated), plus optional `[update] soak_seconds` (default `0` for interactive `lotan update`, `60..1800` for supervised/self-release rollouts at `internal/supervisorflows/self_release.go:421-466`).
  3. On failed health or soak: `update.Rollback` verifies snapshot SHA-256s against `manifest.json`, stages and atomically renames restored binaries (`lotan-server` first, `exe` last — triggering existing `reload.SourceWatch` re-exec on live loops), runs restored `exe update --assets-only --user` (invoking `ReconcileRecorded` -> `recordAlways` at `internal/update/record.go:240-265` to reset reconcile records cleanly to the restored version), and writes `$XDG_STATE_HOME/lotan/rollback/hold.json` (`lotan.rollback.hold/v1`) pinning `blocked_version = <failedVersion>`.
  4. `update.Apply` and `ReleaseWatch` read `hold.json` before upgrading: any release `<= blocked_version` (or any release when `failed_rollback = true`) is refused until cleared via `lotan rollback clear-hold` or superseded by a strictly newer patch after clearing. If rollback itself fails healthcheck -> Circuit Breaker D sets `failed_rollback = true`, halts auto-updates, and escalates `needs-human`.
- **Rejected (Route B — Re-download prior release from GitHub):** Fails offline or during forge/network outages.
- **Rejected (Route C — Symlink switching):** Violates `internal/update/update.go:200` (`IsRegular()`) and breaks `reload.SourceWatch` regular-file hashing. *Preferable only if* OS packages (`deb`/`nix`) owned installation.

### 1.3 `qa-breaker` Persona Authority & Context Isolation Across Pi, Claude, Codex, and Agy
- **Verified Constraint:** Pi (`.lotan/adapters/adapter.toml:66-85`) masks `edit, write, bg_run_pi_attested` on review personas while keeping `bash`; Claude (`internal/adapters/claude.go:13-17`) masks `Edit, MultiEdit, NotebookEdit, Write` while keeping `Bash`; Codex (`internal/adapters/codex.go:9`) consumes rendered skills in the worker sandbox. On Agy (`internal/adapters/render.go:438-446`, `internal/personaaudit/boundaries.go:22`), ALL `role == "review"` personas currently receive only `read_file, list_dir, grep_search, find_by_name` and `personaaudit` flags `run_command` as `review-agy-mutating-tool`.
- **Recommended (Route A — Explicit Audited `review_shell` Allowlist + Clean-Tree Check + Isolated QA Brief):**
  - Add optional `review_shell = ["qa-breaker"]` in `.lotan/adapters/adapter.toml` (`internal/adapters/validate.go:164`, `render.go:438`, `internal/personalint/owned.go:205`, `internal/personaaudit/boundaries.go:22`). On Agy, ONLY `review_shell` review personas receive `run_command` alongside read-only tools while STILL forbidding `write_to_file`, `replace_file_content`, and `invoke_subagent`. All other review personas remain forbidden from `run_command`.
  - Enforce minimum `capable` tier floor for `qa-breaker` in `internal/adapters/persona_floor.go:15`.
  - **Repo Read-Only Enforcement:** `lotan-qa-verify` snapshots `git status --porcelain` before and after `qa-breaker`; ephemeral probes write strictly inside `mktemp -d "${TMPDIR:-/tmp}/lotan-qa-XXXXXX"` and clean up on exit; any dirty repo file fails closed.
  - **Context Isolation Contract (all 4 harnesses):** Orchestrator passes `qa-breaker` a fresh session containing ONLY: (1) worktree path, base ref, head SHA; (2) `git diff origin/<base>...HEAD`; (3) relevant OpenSpec requirements/invariants & public interface contracts; (4) `lotan --json status | jq .lifecycle.qa`. Zero builder transcripts, plans, or author reasoning cross the boundary.
  - **Graduated Regression Cap:** `qa-breaker` returns structured findings only (`must-fix | advisory`, ephemeral repro command, observed vs. expected) and edits zero files. On `must-fix`, the owning engineer fixes the defect and adds **1–3 minimal behavioral regression tests per broken invariant (hard cap 5/change)**, all gated by `test-verifier` + the anti-over-mocking rule. Zero confirmed defects -> zero committed tests.
- **Rejected (Route B — `role = "author"`):** Loses edit/write tool masking and cross-family review routing.
- **Rejected (Route C — Shell-less on Agy):** Breaks harness parity across Pi/Claude/Codex/Agy.

### 1.4 Zero `hub.proto` Churn Dispatch & Roll-Forward `main` Runtime Rollback
- **Recommended (Route A):** Zero edits to `proto/lotan/hub/v1/hub.proto`. Server wakes use existing `SupervisorConnect`/`SupervisorWake` (`internal/hubsupervisor/host.go:405`). Defect fixes are standard `bug` beads labelled `defect`, `defect:repro-required`, `defect-fp:<fp>` with native non-blocking `caused-by` edges and `metadata.defect_origin`, dispatched via standard `workflow = "build"`. `lotan-build` / `lotan-build-direct` detect `defect:repro-required` and invoke `lotan-defect-fix` (red-first repro-or-stop hard gate). Escape retros run via `lotan-supervisor-defects` delegating a read-only `capable` subagent (`lotan-defect-retro`) posting `POST /api/v1/repos/{repoId}/defects/{defectId}/retro`. Tier-2 factory guardrail proposals file a separate `task` bead labelled `gate:ready-pr`, `guardrail:tier2` (never `merged-pr`, never auto-merged). Managed-repo runtime rollback runs trusted `--supervisor-config` `verify_command` / `rollback_command` via `hubdeploy.Executor` (`internal/hubdeploy/executor.go:53`) through a shared post-deploy verify/soak/rollback helper invoked by both `DeployRunner.run` (`internal/hubsupervisor/adapters.go:939`) and `handleDeploy` (`internal/hubserver/supervisor_actions.go:1399`), setting `deploy_hold` + `release_hold` in `hub_release_train`, draining a forward-fix defect bead, and never reverting commits on `main`.
- **Rejected (Route B — New gRPC proto RPCs):** Forces synchronized server/worker upgrades without functional benefit.

### 1.5 Native Non-Blocking `caused-by` & Composition with In-Flight Epics
- **Verified Gap:** `internal/doltbeads/client.go:983` currently accepts only `"blocks"` and `"parent-child"` in `AddDep`, while `sqlRecomputeBlocked` (`internal/doltbeads/queries.go:24,30`) and `beads.BlockingEdges` (`internal/beads/beads.go:205`) ALREADY treat only `"blocks"` as blocking. Similarly, `CreateBeadRequest` (`internal/doltbeads/client.go:863`) and `hubserver.BeadWriter` (`internal/hubserver/supervisor_actions.go:70-80`, where `decodeJSON` enforces `DisallowUnknownFields`) do not yet carry `Metadata`. Adding `depCausedBy = "caused-by"` to `AddDep`, plus `CausedBy []string` and optional `Metadata json.RawMessage` to `CreateBeadRequest` (written atomically in `Create`'s single Dolt transaction via `sqlSetMetadata`) and `hubserver` `beadCreateRequest`/`beadUpdateRequest`/`BeadWriter.SetMetadata`, enables atomic non-blocking `caused-by` edges and `metadata.defect_origin` persistence with zero Dolt schema migration.
- **Approved deferral (Aaron, 2026-12-22):** the mandatory `qa-verify` step on epic acceptance is not part of this change. `lotan-o8zh4` adds it.
- **Composition:** Composes cleanly without hard-blocking on `lotan-64ns` (`epic-acceptance-and-scope-integrity`, which can invoke `lotan-qa-verify` once merged) or `lotan-6yid` (`devops-velocity-self-healing`, disjoint migration tables, HTTP routes, CLI commands, UI tab, and IT IDs).

## 2. Data Models & Wire Contracts

### 2.1 `hubstore` Migration v5 DDL (`internal/hubstore/migrations.go`)
Identical dialect-neutral DDL for SQLite and Postgres, zero edits to v1–v4, no FK to `hub_repos` (explicit cleanup in `sqlStore.DeleteRepo` at `internal/hubstore/store.go:485` and `postgresBackend` drop list in `internal/hubstore/store_test.go:38`):

```sql
CREATE TABLE hub_deploy_soaks (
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
);
CREATE INDEX idx_hub_deploy_soaks_repo_status ON hub_deploy_soaks (hub_repo_id, status, started_at DESC);
CREATE INDEX idx_hub_deploy_soaks_repo_sha ON hub_deploy_soaks (hub_repo_id, deploy_sha);

CREATE TABLE hub_defects (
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
);
CREATE INDEX idx_hub_defects_repo_status ON hub_defects (hub_repo_id, status, last_seen_at DESC);
CREATE INDEX idx_hub_defects_origin_epic ON hub_defects (hub_repo_id, origin_epic);

CREATE TABLE hub_defect_events (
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
);
CREATE INDEX idx_hub_defect_events_repo_time ON hub_defect_events (hub_repo_id, ingested_at DESC);
CREATE INDEX idx_hub_defect_events_defect ON hub_defect_events (defect_id, ingested_at DESC);

CREATE TABLE hub_defect_retros (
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
);
CREATE INDEX idx_hub_defect_retros_repo_epic ON hub_defect_retros (hub_repo_id, origin_epic, created_at DESC);
CREATE INDEX idx_hub_defect_retros_class ON hub_defect_retros (hub_repo_id, escape_class, created_at DESC);
```

Standalone local parity exports `hubstore.OpenDefectsSQLite(ctx, path)` opening `~/.lotan/repos/<key>/defects.sqlite` with the same migration v5 DDL.

### 2.2 Canonical Event, Evidence, Retro & Snapshot Schemas
- **Canonical defect event (`lotan.defect.event/v1`):** `schema`, `event_id`, `source`, `source_kind` (`grafana|alertmanager|sentry|glitchtip|otel|loki|k8s|git-revert|qa-probe|generic`), `repo`, `service`, `environment`, `severity` (`p0..p4`), `state` (`firing|resolved`), `title` (`<=256B`), `error_class`, `top_frame`, `fingerprint` (16-hex deterministic), `deploy_sha`, `release_version`, `occurred_at`, `message` (`<=4KiB`), `stack_trace` (max 32 frames), `attributes` (max 32 scalar entries), `url`. Max HTTP body `1 MiB` (`413`), max `100` events/batch.
- **Sanitized worker evidence (`lotan.defect.evidence/v1`):** max `32 KiB`, written inside `<untrusted-flow-data>` framing: `defect_id`, `fingerprint`, `source_kind`, `severity`, `deploy_sha`, `soak_id`, `origin` (`origin_epic`, `origin_bead`, `origin_commit`, `origin_confidence`), `repro_required: true`, `title`, `error_class`, `top_frame`, `sanitized_message`, `sanitized_stack`, `occurrence_count`, `first_seen_at`, `last_seen_at`.
- **Escape retro report (`lotan.defect.retro/v1`):** `defect_id`, `hub_repo_id`, `origin_epic`, `origin_bead`, `origin_commit`, `origin_confidence`, `escape_stage` (`spec-gap|over-mocked-test|qa-probe-missed|review-missed|soak-missed|env-drift|unknown`), `escape_class`, `root_cause_summary`, `why_missed`, `sibling_findings[]` (`fingerprint`, `file`, `line`, `symbol`, `summary`, `confidence`, `bead_id`), `guardrail_proposals[]` (`tier`, `kind`, `target_path`, `rationale`), `tier2_eligible`, `tier2_trigger_reason`.
- **Host rollback manifests (`$XDG_STATE_HOME/lotan/rollback/`):** `snapshots/<YYYYMMDDTHHMMSSZ>-<version>/manifest.json` (`lotan.rollback.snapshot/v1`: `snapshot_id`, `version`, `created_at`, `exe_path`, `exe_sha256`, `server_path`, `server_sha256`, `reconcile_records[]`, `user_assets_sha256`) and `hold.json` (`lotan.rollback.hold/v1`: `blocked_version`, `restored_version`, `snapshot_id`, `reason`, `failed_rollback`, `defect_bead`, `set_at`).

### 2.3 Configuration Contracts
- **Committable data-only `[qa]` in `.agents/lifecycle.toml`** (layered `Core -> Global -> Repo -> HomeLocal`, mirroring `internal/lifecycleconfig/ux.go:22-140`, executed ONLY inside worker sandboxes):
  `enabled` (bool, default `false`), `paths` ([]string, required non-empty when `enabled = true`, rejects `/`, `\`, `..`, drive prefix, control chars), `setup_command` (*string), `probe_command` (*string), `preview_url` (*string, http/https no userinfo), `max_probes` (int `1..20`, default `6`), `timeout_seconds` (int `30..1800`, default `300`), `guidance` (*string).
- **Local-only `[supervisor.defects]` & `[update]` rollback keys** (refused exit `2` in `.agents/lotan.toml`):
  - `[supervisor.defects]`: `enabled`, `poll_interval` (`15s..1h`, default `1m`), `retention_days` (`7..365`, default `90`), `drain_mode` (`auto|ask|bead-only`, default `auto`), `max_drain_priority` (`0..4`), `max_open_defects_per_repo` (`1..20`, default `5`), `max_daily_auto_prs_per_repo` (`1..10`, default `3`), `storm_window` (`1m..1h`, default `5m`), `storm_threshold` (`3..100`, default `10`), `storm_cooldown` (`5m..24h`, default `30m`), `max_fix_attempts` (`1..5`, default `2`), `recurrence_window` (`1h..720h`, default `168h`), `inbound_revert_poll` (bool).
  - `[update]`: `soak_seconds` (`0..1800`, default `0`), `rollback_keep_snapshots` (`1..10`, default `3`).
- **Trusted server `--supervisor-config`:**
  - `[flows.defects] enabled = bool`, `[defects]` (same breaker/retention knobs), `[defects.webhooks.<name>]` (`enabled`, `mapper`, `secret_file` XOR `secret_env`, `target_repo`, `drain_mode`).
  - `[deploy.adapters.<name>]`: adds `verify_command` ([]string, absolute non-shell), `verify_timeout` (default `2m`), `rollback_command` ([]string, absolute non-shell), `rollback_timeout` (default `5m`), `soak_window` (`0` or `30s..24h`), `soak_error_threshold` (`0` = unset -> default `1` in Go struct validation for backwards compatibility with existing callers, `1..100` in TOML config where explicit `<= 0` fails exit `2`). Startup fails exit `2` on shell/relative argv, `soak_window > 0` without `rollback_command`, or XOR secret violation.

## 3. Security, Redaction, Prompt-Injection & Trust Boundaries

1. **Ingest-Time Secret + PII Redaction (`internal/redact/pii.go`):** `PII` + `SecretsAndPII` scrub PEM keys, URL userinfo, Bearer/Basic auth headers, `token`/`secret`/`password`/`api_key`/`cookie`/`session` assignments, known prefixes (`gh*`, `hvs.`, `sk-`, `AKIA*`), JWTs (`eyJ*.eyJ*.*`), emails, phone numbers, SSNs, Luhn-valid payment cards, and non-loopback IPv4/IPv6 addresses (`[REDACTED_PII]`), while preserving file:line stack frames, git SHAs, semver strings, and loopback `127.0.0.1`/`::1`. Runs synchronously at ingest before DB writes, bead updates, evidence output, or wakes.
2. **Prompt-Injection Taint Framing:** External defect fields are control-scrubbed (`term.ScrubTerminalText`), size-bounded, JSON-escaped (`\u003c`/`\u003e` prevents `</untrusted-flow-data>` breakout, matching `internal/supervisorflows/wake.go:128-146`), and enclosed in `<untrusted-flow-data>` in both supervisor wakes and worker evidence bundles.
3. **Untrusted-Repo Isolation:** `[qa]` commands never run on `lotan-server`; `verify_command`/`rollback_command` live strictly in trusted `--supervisor-config`; webhook Bearer tokens are route-and-source isolated (`401` elsewhere, `403` for `RoleWorker`); `POST /api/v1/repos/{repoId}/defects/resume` is `RoleAdmin` human-only (`humanOnlyRoute`).

## 4. Failure Modes, Blast Radius & Load-Bearing Assumptions

- **4 Mandatory Hard Circuit Breakers:**
  1. *Repro-or-stop:* `defect:repro-required` build makes zero production edits if red-first repro fails; labels `needs-human`, escalates, stops fail-closed.
  2. *Per-repo caps:* `openDefects >= max_open_defects_per_repo` or `dailyAutoPRs >= max_daily_auto_prs_per_repo` suppresses new auto-drains (`defect-cap-reached`).
  3. *Deploy-soak collapse & storm breaker:* Alerts during an active `soaking` deploy collapse onto 1 deploy regression + trigger runtime rollback + holds; `>= storm_threshold` distinct fingerprints within `storm_window` sets `storm_paused` until cooldown or `RoleAdmin` `/defects/resume`.
  4. *Oscillation & failed-rollback breaker:* Recurrence after `fix_deploy_sha` (or `fix_attempts >= max_fix_attempts`) marks `oscillating` (`needs-human`); failed `rollback_command` or failed host post-rollback healthcheck sets `rollback_failed` / `failed_rollback = true`, preserves holds, and escalates `needs-human`.
- **Load-Bearing Assumptions:**
  1. Single active `lotan-server` writer per `hubstore` (`internal/hubstore/store.go:25`); concurrent webhook upserts remain idempotent on `UNIQUE (hub_repo_id, fingerprint)`.
  2. Operator-supplied `verify_command` and `rollback_command` scripts are idempotent and honor `LOTAN_ROLLBACK_TARGET_SHA` / `LOTAN_DEPLOY_SHA`.
  3. Dolt `dependencies.type` is an unconstrained `VARCHAR` (`internal/doltbeads/queries.go:123`), so `caused-by` needs zero Dolt schema migration.
  4. Model credentials and `$10` budget for mandatory `lotan skill eval` are available when building `pkg-personas-skills-qa`.

## 5. Testing Strategy & `## IT Impact`

Per `docs/testing.md`, unit tests (`mise run go:test:race`) verify PII/secret redaction, all 8 mappers, fingerprinting, all 4 breakers, Tier-2 eligibility, `hubstore` v5 CRUD/pruning, `[qa]` layering, `update` snapshot/health/rollback/hold pins, `hubdeploy` verify+rollback, `doltbeads` non-blocking `caused-by`, `hubserver` webhook token isolation, and `adapters`/`personaaudit` `review_shell` checks. Hub Web UI runs `mise run hubui:build && mise run hubui:test && mise run hubui:verify` (WCAG 2.2 AA). Skills/personas run `go:adapters:check`, `go:personas:lint`, `go:skills:lint`, and mandatory `lotan skill eval prepare/run/score`.

### `## IT Impact`

Current `main` Tier-1 count: **41** scenarios. Action: **`add` 3 Tier-1 scenarios** (41 -> **44**, within `25–45` target, under `50` warn and `60` fail, zero `time.Sleep`), **`update` 1 Tier-2 scenario**, **`retire` 0**. IDs skip `IT-HUB-12..14`, `IT-SUP-08`, and `IT-ISO-06` to avoid colliding with in-flight `lotan-64ns` and `lotan-6yid`:

| Action | ID | File | Boundary | Capabilities / SpecRefs Protected |
|---|---|---|---|---|
| `add` | `IT-HUB-15` | `internal/itest/seam_hub_test.go` | `hub` | `openspec/specs/lotan/supervisor-server-actions/spec.md`: `POST /api/v1/defects/ingest/{source}` (Sentry, Grafana bridged with `AlertsFlow`, OTel, inbound `git-revert`), per-source token isolation (`200`/`401`/`403` + `defect.ingest` audit), ingest-time secret+PII redaction + `<untrusted-flow-data>`, smoke+soak+auto-`rollback_command`+holds+forward-fix `caused-by` bead (zero `main` revert), all 4 circuit breakers (soak collapse, storm pause + `RoleAdmin`-only `/defects/resume`, caps, oscillation & failed-rollback halt), `GET /defects*`, `/soaks`, `POST /retro`, `POST /rollback` |
| `add` | `IT-SUP-09` | `internal/itest/seam_supervisor_test.go` | `supervisor` | `openspec/specs/lotan/cli/spec.md`, `openspec/specs/lotan/configuration/spec.md`: `lotan defect list/show/ingest/retro/resume`, `lotan rollback status/list/apply/clear-hold`, `lotan supervisor defects --json` & `plugins --json`, local-only refusal of `[supervisor.defects]` & `[update] soak_seconds` in `.agents/lotan.toml`, `[qa]` layering & `status` rendering, and host pre-upgrade XDG snapshot -> failed post-update healthcheck -> atomic restore + reconcile reset + bad-version hold pin |
| `add` | `IT-ISO-07` | `internal/itest/seam_isolation_test.go` | `isolation` | `openspec/specs/lotan/payload/spec.md`, `openspec/specs/lotan/tiers/spec.md`, `openspec/specs/lotan/testing/spec.md`: `[qa]` data-only isolation, `qa-breaker` 4-harness rendering (Pi `excludeTools`, Claude `disallowedTools` keeping `Bash`, Codex skill, Agy `review_shell` granting `run_command` while masking edit/write/spawn), `personaaudit` non-`review_shell` refusal, `capable` tier floor refusal, and clean payload archive excluding `evals/`/`tests/` |
| `update` | `IT-LIVE-04` | `internal/itest/live/seam_postgres_live_test.go` | `live` | Real Postgres `hubstore` migration v5 (`hub_defects`, `hub_defect_events`, `hub_deploy_soaks`, `hub_defect_retros`) CRUD, `DeleteRepo` cleanup, and `PruneDefects` |

Manifest bindings sealed in `internal/itaudit/manifests.go`:
- `Plugins["defects"]`: `"it:IT-SUP-09"`
- `Commands["defect"]`, `Commands["rollback"]`: `"it:IT-SUP-09"`
- `Routes`: `"POST /api/v1/defects/ingest/{source}"` (`AuthWebhook`), `"GET /api/v1/repos/{repoId}/defects"`, `"GET /api/v1/repos/{repoId}/defects/{defectId}"`, `"POST /api/v1/repos/{repoId}/defects/{defectId}/retro"`, `"POST /api/v1/repos/{repoId}/defects/resume"`, `"GET /api/v1/repos/{repoId}/soaks"`, `"POST /api/v1/repos/{repoId}/rollback"` -> `"it:IT-HUB-15"`.
