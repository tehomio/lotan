# Design: End-to-End Agentic Release Pipeline & Golden Bug-Bead Regression Suite (`agentic-release-pipeline`)

## 1. Architectural Route Comparisons & Load-Bearing Assumptions

### 1.1 Pre-Release Qualification Gate & Pipeline Control Plane

| Route | Shape | Verdict | Trade-off |
|---|---|---|---|
| **A (Selected)** | Pure-Go `internal/releaseplan` (risk scorer, `migrations.go` AST collision detector, approval schemas, state helpers) + `hubstore` migration `v7` relational tables (`hub_release_plans`, `hub_release_qualifications`, `hub_release_promotions`) + `hubsupervisor.ReleasePipelineManager` composing with `#519` `ReleasePRManager` and `lotan-lgw5` `DefectsFlow`/`DeployRunner`. | **Selected** | Clean separation of concerns: relational queries power Hub UI/CLI/API filtering, `#519` `ReleasePRManager` checks a single read-only `AttestationGate` interface before merging stable Release PRs, and `hubserver` stays free of `hubsupervisor`/`hubforge` imports. |
| **B (Rejected)** | Embed Release Plans, RC attestations, and Promotion Rings as JSON blobs inside `hub_release_prs` (`#519`) or `hub_flow_state`. | Rejected | Couples `continuous-gitops` (`tevel`, which has no Release Please PRs) to `hub_release_prs`, prevents indexed queries over `(repo, head_sha, status)`, and breaks multi-cycle RC history. |
| **C (Rejected)** | Store attestations exclusively as GitHub Commit Statuses / PR checks and enforce via branch protection. | Rejected | Cannot enforce solo-vs-batch cross-PR train exclusion, risk-tiered human approvals (`release-plan-approve` vs `release-promote`), post-release soak freeze, or offline CLI parity. |

### 1.2 Golden Bug-Bead Regression Suite Storage & Execution

| Route | Shape | Verdict | Trade-off |
|---|---|---|---|
| **A (Selected)** | Extend `internal/bench` with additive optional `[regression]` task metadata (`Task.Regression`), optional `Manifest.Kind`, fail-closed `ExecOptions.MaxCostUSD` (matching `internal/skilleval/cost.go`), and a sibling dataset `.agents/benchmarks/release-regression/` driven by `internal/releasegolden` (`Tier A` zero-LLM deterministic binary replay + `Tier B` sliced `bench.Execute`). | **Selected** | Zero breaking changes to `lotan.bench.*/v1` or `bench.sqlite` schema v1; `lotan bench validate` validates both datasets offline; Tier A spends zero LLM tokens and finishes in `<= 5m` on every RC; Tier B reuses `evalcore`'s worktree isolation, pricing table, and `bench.sqlite` history. |
| **B (Rejected)** | Build a standalone YAML/SQLite benchmark runner outside `internal/bench`. | Rejected | Duplicates git worktree checkout, surface stripping, pricing, code-grader execution, and Hub read-only inspection. |
| **C (Rejected)** | Run all historical bug beads through LLM trials on every RC without tiering or graduation. | Rejected | Unbounded RC cost and wall-clock time; violates the `<= 20m` deterministic / `<= 15m` agentic budgets as the corpus grows. |

### 1.3 CLI Command Surface (`lotan release`)

| Route | Shape | Verdict | Trade-off |
|---|---|---|---|
| **A (Selected)** | Sub-verb dispatch inside existing `runReleaseSubcommand` (`internal/cli/lifecycle_release_cmd.go:46`): dispatch exact closed set `plan\|qualify\|status\|promote\|waive\|golden` to `internal/cli/release_pipeline_cmd.go` & `release_golden_cmd.go`; preserve zero-arg and flag-leading (`--run`, `--reason`, `--keep-bead`, `--remove-worktree`) legacy run-teardown behavior. | **Selected** | Satisfies Decision 9 verbatim (`lotan release plan\|qualify\|status\|promote\|waive\|golden`), preserves 100% compatibility with existing `lotan release --run` scripts/tests, and upgrades `Commands["release"]` in `internal/itaudit/manifests.go:753` cleanly to `it:IT-SUP-11`. |
| **B (Rejected)** | Break `lotan release --run` or move it to `lotan run release`. | Rejected | Breaks documented CLI contracts and existing `lifecycle_cmd_part2_test.go` / `lifecycle_archive_summary_test.go`. |

### 1.4 Load-Bearing Assumptions

1. `#519` (`lotan-envxj`, migration `v5`, `ReleasePRManager`) and `lotan-lgw5` (migration `v6`, `qa-breaker`, `hubdeploy` verify/soak/rollback, `DefectsFlow`, `caused-by`) merge before Build execution of this epic begins.
2. `.github/workflows/release.yml` accepts `workflow_call` input `tag` from `refs/heads/main` workflows using Vault OIDC role `lotan-release`, and `tevel/infra/layers/50-platform/terraform/vault/prod/github-actions-lotan.tf:36-64` binds BOTH `job_workflow_ref` AND `workflow_ref` (`lotan_release_callers`). Therefore, adding `"${local.lotan_workflow}/rc_qualify.yml@${local.lotan_main_ref}"` to `lotan_release_callers` and operator-applying `vault/prod` in `tehomio/tevel` is an explicit prerequisite before `.github/workflows/rc_qualify.yml` can invoke `release.yml` via `workflow_call` (keeping every job strictly guarded to `github.ref == 'refs/heads/main'` so Vault OIDC trust is never widened to PR branches). Similarly, `zaphon`'s `rc_qualify_zaphon.yml` requires adding its `@refs/heads/main` `workflow_ref` to `zaphon-moloch-ci-rw` in `tevel/infra/layers/50-platform/terraform/vault/prod/github-actions-zaphon-moloch.tf`.
3. `internal/hubserver` never imports `internal/hubsupervisor` or `internal/hubforge`; shared approval card contracts (`release-plan-approve`, `release-promote`) live in `internal/releaseplan/approvals.go`.
4. Single active `lotan-server` writer per `hubstore`; concurrent CI qualification posts are idempotent on `(hub_repo_id, head_sha, component, cycle)`.
5. Untrusted-repo isolation is absolute: `.agents/lifecycle.toml` `[release.pipeline]` carries data-only patterns and numeric caps (zero commands/URLs/secrets); trusted staging/prod deploy & soak adapters live exclusively in server `--supervisor-config`.

---

## 2. End-to-End Architecture & State Machines

```mermaid
flowchart TB
  subgraph Plan["1. Risk-Aware Release Planning"]
    pr["Open Epic / Capability PRs"] --> scorer["internal/releaseplan Risk Scorer\n+ migrations.go Collision Detector"]
    scorer -->|"patch | batchable | solo"| planTbl[("hub_release_plans (v7)")]
    planTbl -->|"batchable / solo"| apprPlan["hub_approvals: release-plan-approve\n(RoleAdmin)"]
    planTbl -->|"enforces active train"| gate["releasetrain + hubcloseout.CheckMerge\n(blocks incompatible PRs / collisions)"]
  end

  subgraph RC["2. Main-as-RC & Two-Layer Qualification"]
    main["main HEAD (RC commit)"] --> rcTag["v&lt;next&gt;-rc.&lt;N&gt;.&lt;sha7&gt;\nvia release.yml (workflow_call)"]
    rcTag --> l1["Layer 1 Deterministic Matrix (&lt;=20m)\nRC Sandbox (v(N-1)-&gt;RC PG, Dolt, bd v1.3.4,\nCLI upgrade, Playwright) + Tier A Golden (&lt;=5m)"]
    rcTag --> l2["Layer 2 Agentic QA (&lt;=15m, read-only)\nqa-breaker diff-scoped + Tier B Golden\n(5-8 sliced tasks, --max-cost-usd)"]
    l1 & l2 -->|"pass"| attest[("hub_release_qualifications (v7)\nReleaseReadiness pinned to head_sha")]
    l1 & l2 -->|"fail (cycle &lt;= 2)"| fixBead["File repro-first bug bead\n(cycle &gt; 2 -&gt; needs-human)"]
    l1 -->|"high-risk / solo / migration / UI"| stage["Ring 0b: tevel k8s ns dev\nlotan-server-staging"]
  end

  subgraph Stable["3. Stable Cut & Ringed Promotion"]
    attest -->|"head_sha match (or Admin waiver)"| rpm["#519 ReleasePRManager"]
    planTbl -->|"solo / major"| apprProm["hub_approvals: release-promote\n(RoleAdmin)"]
    apprProm --> rpm
    rpm -->|"merge Release Please PR"| stable["Stable Tag vX.Y.Z + Image + Binaries"]
    stable --> ring1["Ring 1: Prod Soak (lgw5 hubdeploy + probes)\nhub_release_promotions (v7)"]
    ring1 -->|"healthy"| ring2["Ring 2: Fleet / Workstation Rollout"]
    ring1 -->|"soak failed"| freeze["Auto-Rollback (lgw5) + release_hold\n+ patch-only + Freeze Queued Plans\n+ Drain caused-by Fix Bead + Golden Scaffold"]
  end
```

### 2.1 `ReleasePlan` State Machine (`hub_release_plans.state`)

```mermaid
stateDiagram-v2
    [*] --> draft
    draft --> awaiting_plan_approval: risk in {batchable, solo}
    draft --> active: risk == patch (auto-admitted)
    awaiting_plan_approval --> active: RoleAdmin approves release-plan-approve
    awaiting_plan_approval --> cancelled: RoleAdmin rejects / supersedes
    active --> qualifying: target PRs merged -> RC cut at head_sha
    qualifying --> active: RC failed & cycles_used < max_rc_cycles (fix bead drained)
    qualifying --> needs_human: RC failed & cycles_used >= max_rc_cycles
    qualifying --> awaiting_promotion_approval: RC passed & risk == solo (or major)
    qualifying --> promoting: RC passed & risk in {patch, batchable}
    awaiting_promotion_approval --> promoting: RoleAdmin approves release-promote
    promoting --> soaking: stable tag published & Ring 1 deploy started
    soaking --> released: Ring 1 soak healthy -> Ring 2 open
    soaking --> frozen: Ring 1 soak failed -> rollback + release_hold + patch-only
    active --> frozen: peer soak failure or admin freeze
    qualifying --> frozen: peer soak failure or admin freeze
    frozen --> active: RoleAdmin clears release_hold & resumes plan
    needs_human --> qualifying: RoleAdmin/fix updates head_sha or waives RC
```

### 2.2 `ReleaseQualification` State Machine (`hub_release_qualifications.status`)

- States: `queued` -> `running` -> `passed` | `failed` | `waived` | `superseded`.
- **Strict `head_sha` pin invariant:** `AttestationSatisfied(q, headSHA)` returns `true` iff `strings.EqualFold(q.HeadSHA, headSHA)` AND (`q.Status == "passed"` OR (`q.Status == "waived"` AND `q.WaiverRole == "admin"` AND `strings.TrimSpace(q.WaiverReason) != ""`)). Any push moving `main` or PR `head_sha` marks prior rows `superseded` and re-blocks `#519` `ReleasePRManager`.

### 2.3 `ReleasePromotion` State Machine (`hub_release_promotions.ring` & `.status`)

- Rings: `ring0_rc` -> `ring0_staging` (required when `plan.RequiresStaging == true`) -> `ring1_prod_soak` -> `ring2_fleet`.
- Statuses: `pending` -> `deploying` -> `soaking` -> `healthy` | `rolled_back` | `rollback_failed` | `frozen`.

---

## 3. Deterministic Risk Scoring Formula & `migrations.go` Collision Detector (`internal/releaseplan/`)

Zero third-party dependencies beyond stdlib (`go/ast`, `go/parser`, `go/token`, `regexp`).

### 3.1 Risk Signal Table & Classification (`risk.go`)

Given candidate PR/epic inputs (`Title`, `Labels`, `BeadType`, `ChangedFiles []string`, `DiffLines int`, `PriorEscapes int`, `TargetRepos []string`, optional `MigrationsContent []byte`, and repo `[release.pipeline.risk_paths]`):

| Signal | Trigger Condition | Points | Forces `solo`? |
|---|---|---|---|
| **DB migration** | Touches `internal/hubstore/migrations.go` (adds `version: N`) or configured `migration_files` / `**/migrations/**` | `+50` | **Yes** |
| **Migration version collision** | AST-parsed added `version: N` duplicates `main` or another open candidate PR | `+100` (hard block) | **Yes + `collision_blocked`** |
| **Proto / wire contract** | Touches `proto/**/*.proto` or configured `proto_files` | `+50` | **Yes** |
| **Security / auth / Vault / sandbox / deploy / update** | Matches `internal/{hubvault,hubdeploy,hubrotate,sandbox,update,redact,security}/`, `internal/hubserver/auth.go`, `internal/config/enterprise.go`, `.github/workflows/release*.yml`, or `risk_paths.solo_prefixes` / `solo_tokens` | `+40` | **Yes** |
| **Cross-repo coupling** | PR/epic metadata names `companion_repo` / `companion_epic` or touches `>1` repo | `+35` | **Yes** |
| **Major semver / breaking change** | Conventional Commit `!` or `breaking`/`breaking-change` label or `X.0.0` | `+50` | **Yes** |
| **Large capability diff** | `DiffLines > 2500` or `len(ChangedFiles) > 40` | `+25` | No (pushes `>= 50` over threshold) |
| **Recent escape history** | Originating subsystem/prefix had `>= 1` confirmed escaped defect in last 30d (`PriorEscapes > 0`) | `+15 * min(PriorEscapes, 2)` | No |
| **Hub UI / agent asset surface** | Touches `internal/hubui/`, `.lotan/{skills,personas,workflows}/`, `.beads/formulas/` | `+15` | No (triggers Tier B Golden + K8s `dev` staging if UI/server) |
| **Patch-only change** | `releasetrain.ClassifyPR == ClassPatchSafe`, zero `solo` triggers, score `< 20` | `0..19` | No -> **`patch`** |

**Classification Precedence:**
1. Any `solo` trigger fired OR `TotalScore >= 50` -> **`train_kind = "solo"`** (`requires_plan_approval = true`, `requires_promote_approval = true`, `requires_staging = true` when touching server/migration/UI/deploy/proto).
2. Else `releasetrain.ClassifyPR == ClassPatchSafe` AND `TotalScore < 20` AND zero capability signals -> **`train_kind = "patch"`** (`requires_plan_approval = false`, `requires_promote_approval = false`, auto-releases after green RC).
3. Else -> **`train_kind = "batchable"`** (`requires_plan_approval = true`, `requires_promote_approval = false`, batchable up to `max_batch_items = 4` and `max_batch_score = 75` with zero file/migration overlap).

### 3.2 AST-Based `migrations.go` Version-Collision Detector (`migrations_check.go`)

- Uses `go/parser` + `go/ast` to parse `var migrations = []migration{ ... }` in `internal/hubstore/migrations.go` and extract every integer literal in `version: <N>`.
- `DetectMigrationVersions(src []byte) ([]int, error)` returns sorted versions and flags any duplicate or non-contiguous jump inside a single file.
- `CheckMigrationCollisions(mainVersions []int, candidates []MigrationCandidate) []MigrationCollision`:
  - Computes `added = candidate.Versions \ mainVersions` per candidate PR.
  - Emits hard collision `migration-version-collision` whenever:
    - Any candidate adds `v <= max(mainVersions)`, OR
    - Two open candidate PRs claim the same `version: N`, OR
    - A candidate skips an integer (`v > max(mainVersions) + 1` without a sequenced predecessor in the plan).
  - Server-side `ReleasePlan` creation refuses colliding PRs in the same batch and reports exact rebase order (e.g., `#519 -> v5`, `lgw5 -> v6`, `agentic-release-pipeline -> v7`).

### 3.3 Server-Enforced Release Train Integration (`internal/releasetrain/plan_gate.go`, `internal/hubcloseout/merge.go`)

- Extend `hubcloseout.MergeRequest` additively with:
  - `ActivePlan *releasetrain.ActivePlanGate` (`PlanID`, `TrainKind`, `State`, `AllowedPRs []int`, `AllowedEpics []string`, `RCInFlight bool`, `MigrationCollision bool`)
  - `ReleaseReadiness *releasetrain.ReadinessGate` (`Required bool`, `AttestedHeadSHA string`, `Status string`, `PromotionApproved bool`, `PromotionRequired bool`)
- `hubcloseout.CheckMerge(req)` enforces (preserving `HumanOverride: true` for non-`release_hold` operator overrides and backward compatibility when new pointers are `nil`):
  1. Existing `releasetrain.AllowsMerge(req.Mode, req.ReleaseHold, class)`.
  2. **Active Release Plan train guard** (non-Release-Please PRs):
     - `ActivePlan.MigrationCollision` -> refuse `409 migration-version-collision`.
     - `(ActivePlan.TrainKind == "solo" || ActivePlan.RCInFlight)` and `class == ClassCapability` and PR/epic not in `AllowedPRs`/`AllowedEpics` -> refuse `409 release-plan-blocked`.
     - `ClassPatchSafe` remains allowed during non-frozen plans unless `RCInFlight && ActivePlan.TrainKind == "solo"` (or `release_hold`).
  3. **Pre-Release Qualification Gate** (Release Please PRs `ClassReleasePatch|ClassReleaseMinor|ClassReleaseMajor`):
     - When `ReleaseReadiness != nil && ReleaseReadiness.Required`:
       - Missing/stale/failed attestation for `req.HeadSHA` -> refuse `409 rc-qualification-required`.
       - `PromotionRequired && !PromotionApproved` -> refuse `409 release-promote-approval-required`.
- `#519` `ReleasePRManager` (`internal/hubsupervisor/release_prs.go`) consults `AttestationGate` before transitioning a Release Please PR from `awaiting_ci` -> `merging` (or creating a `release-pr-merge` card), keeping unattested PRs held with `last_error = "awaiting RC qualification for <sha7>"`.

---

## 4. Database Schema (`hubstore` Migration `v7`, `internal/hubstore/migrations.go`)

Purely additive dialect-neutral SQLite + Postgres DDL; zero edits to `v1`–`v6`. Uses `REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE` (matching `#519` `hub_release_prs`) and adds all three tables to `postgresBackend` teardown in `internal/hubstore/store_test.go`.

```sql
CREATE TABLE hub_release_plans (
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
  created_by                TEXT NOT NULL DEFAULT '',
  created_at                TEXT NOT NULL,
  updated_at                TEXT NOT NULL
);
CREATE INDEX idx_hub_release_plans_repo_state ON hub_release_plans (hub_repo_id, state, updated_at DESC);

CREATE TABLE hub_release_qualifications (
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
);
CREATE INDEX idx_hub_release_qual_repo_sha ON hub_release_qualifications (hub_repo_id, head_sha, updated_at DESC);
CREATE INDEX idx_hub_release_qual_plan ON hub_release_qualifications (plan_id, cycle DESC);

CREATE TABLE hub_release_promotions (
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
);
CREATE INDEX idx_hub_release_promo_repo_ring ON hub_release_promotions (hub_repo_id, ring, status, updated_at DESC);
```

Store interface (`internal/hubstore/release_pipeline.go`, embedded in `hubstore.Store`):
- `PutReleasePlan`, `GetReleasePlan`, `ListReleasePlans(ctx, ReleasePlanFilter)`, `UpdateReleasePlan`, `FreezeQueuedReleasePlans(ctx, hubRepoID, reason, now) (int, error)`
- `UpsertReleaseQualification`, `GetReleaseQualification`, `LatestQualificationForSHA(ctx, hubRepoID, headSHA, component)`, `ListReleaseQualifications(ctx, ReleaseQualificationFilter)`, `SupersedeOldQualifications(ctx, hubRepoID, component, activeHeadSHA, now)`
- `UpsertReleasePromotion`, `GetReleasePromotion`, `ListReleasePromotions(ctx, ReleasePromotionFilter)`

---

## 5. Hub HTTP API, Auth Tiers, Approval Cards & SSE (`internal/hubserver/`)

Zero `proto/lotan/hub/v1/hub.proto` edits. SSE adds `ChangeReleasePipeline ChangeKind = "release-pipeline"` in `internal/hubserver/registry.go`, `api.go`, and `notify.go`.

| Route | Auth Tier (`manifests.go`) | `RoleSupervisor`? | Purpose & Audit Action |
|---|---|---|---|
| `GET /api/v1/repos/{repoId}/release-plans` | `AuthAdmin` | Allowed (repo-scoped) | List release plans (`?state=&component=`) |
| `POST /api/v1/repos/{repoId}/release-plans` | `AuthAdmin` | Allowed (repo-scoped) | Compute risk + collision check, persist plan, open `release-plan-approve` card if `batchable`/`solo` (`release_plan.create`) |
| `GET /api/v1/repos/{repoId}/release-plans/{planId}` | `AuthAdmin` | Allowed (repo-scoped) | Get single plan with risk reasons, collision diagnostics, and linked qualifications |
| `POST /api/v1/repos/{repoId}/release-plans/{planId}/promote` | `AuthAdmin` | **Refused `403` (`humanOnlyRoute`)** | Admin promotes qualified `solo`/major plan (verifies exact `head_sha` passing attestation; `409 rc-qualification-required` otherwise; audits `release_plan.promote`) |
| `POST /api/v1/repos/{repoId}/release-plans/{planId}/freeze` | `AuthAdmin` | Allowed (repo-scoped) | Freeze plan (`release_plan.freeze`) |
| `GET /api/v1/repos/{repoId}/release-qualifications` | `AuthAdmin` | Allowed (repo-scoped) | List RC qualifications (`?head_sha=&plan_id=&status=`) |
| `POST /api/v1/repos/{repoId}/release-qualifications` | `AuthAdmin` | Allowed (repo-scoped) | Record/update RC qualification & `ReleaseReadiness` attestation (`lotan.release.readiness/v1`); enforces caps (`<=20m` L1, `<=15m` L2, `cycle <= max_rc_cycles`), audits `release_qual.record` |
| `POST /api/v1/repos/{repoId}/release-qualifications/{qualId}/waive` | `AuthAdmin` | **Refused `403` (`humanOnlyRoute`)** | Admin-only audited waiver pinned to `head_sha` + non-empty `reason` (`<=1024B`); audits `release_qual.waive` |
| `GET /api/v1/repos/{repoId}/release-promotions` | `AuthAdmin` | Allowed (repo-scoped) | List Ring 0/1/2 promotion rows (`?ring=&status=`) |
| `POST /api/v1/repos/{repoId}/release-promotions/{promoId}/soak-result` | `AuthAdmin` | Allowed (repo-scoped) | Report Ring 1 soak `healthy` (opens Ring 2) or `failed` (triggers rollback + `release_hold` + `patch-only` + freezes queued plans + drains repro-first `caused-by` fix bead; audits `release_promo.soak`) |

- **`humanOnlyRoute` (`internal/hubserver/auth.go:658`):** Add `release-plans/{id}/promote` and `release-qualifications/{id}/waive`.
- **`supervisorRoute` (`internal/hubserver/auth.go:676`):** Allow `release-plans`, `release-qualifications`, and `release-promotions` under `/api/v1/repos/{repoId}/...` (human-only sub-actions stay blocked).
- **Approval cards in `hub_approvals` (`internal/releaseplan/approvals.go`):**
  - `release-plan-approve`: deterministic ID `relplan-<sha256(repo|planId)[:16]>`; approving via `POST /api/v1/approvals/{id}/decide` validates zero collision and no `release_hold` before resolving (`409` leaves card `pending`), transitions `awaiting_plan_approval -> active`, and opens `accepting-capabilities` when needed.
  - `release-promote`: deterministic ID `relprom-<sha256(repo|planId|headSHA)[:16]>`; approving verifies `AttestationSatisfied(headSHA)` before resolving (`409` leaves card `pending`), transitions `awaiting_promotion_approval -> promoting`, and unblocks `#519` `ReleasePRManager` for that exact `head_sha`.

---

## 6. Trusted `--supervisor-config` & Repo `[release.pipeline]` Schemas

### 6.1 Committable Data-Only `[release.pipeline]` in `.agents/lifecycle.toml` (`internal/lifecycleconfig/release_pipeline.go`)

Layered `Core -> Global -> Repo -> HomeLocal`. Strictly data-only (zero commands, URLs, or secrets; never executed by `lotan-server`):

```toml
[release.pipeline]
archetype = "versioned-artifact"        # "versioned-artifact" | "staged-monorepo" | "continuous-gitops"
deterministic_timeout_minutes = 20      # bounds: 1..20 (hard ceiling 20m)
agentic_timeout_minutes = 15            # bounds: 1..15 (hard ceiling 15m)
max_rc_cycles = 2                       # bounds: 1..2 (hard ceiling 2)
staging_required_for = ["solo", "migration", "ui"]
golden_dataset_dir = ".agents/benchmarks/release-regression"
tier_a_timeout_minutes = 5              # bounds: 1..5
tier_b_max_tasks = 8                    # bounds: 1..8
tier_b_max_cost_usd = 5.0               # finite > 0, <= 25.0

[release.pipeline.risk_paths]
solo_prefixes = [
  "internal/hubstore/migrations.go",
  "proto/",
  "internal/hubvault/",
  "internal/hubdeploy/",
  "internal/sandbox/",
  "internal/update/",
]
solo_tokens = ["auth", "vault", "sandbox", "migration", "deploy", "update"]
migration_files = ["internal/hubstore/migrations.go"]
proto_files = ["proto/lotan/hub/v1/hub.proto"]
```

Path validation rejects leading `/`, `\`, `..`, and control characters.

### 6.2 Local-Only `[release_pipeline]` (`internal/config/release_pipeline.go`)

Strictly local-only in `~/.lotan/config.toml` / `~/.lotan/repos/<key>/config.toml`, **refused exit `2` in committed `.agents/lotan.toml`** (sealed in `internal/itaudit/manifests.go` `ConfigTables["release_pipeline"] = TrustLocalOnly`). Holds local CLI defaults (`golden_model`, `golden_tier`, `golden_max_cost_usd`, `rc_sandbox_image`, `hub_repo_id`).

### 6.3 Trusted Server `--supervisor-config` (`internal/hubcmd/supervisor_config.go`)

Never read from repository checkouts. Fails startup with exit `2` on unknown keys, caps exceeding `20m`/`15m`/`2` cycles, unknown deploy adapter references, or `enabled = true` without a server forge:

```toml
[release_pipeline]
enabled = true
poll_interval = "2m"                    # bounds 30s..1h
require_attestation_for_release_pr = true
deterministic_cap = "20m"               # max 20m
agentic_cap = "15m"                     # max 15m
max_rc_cycles = 2                       # max 2

[repos."tehomio/lotan".release_pipeline]
archetype = "versioned-artifact"
rc_qualify_workflow = "rc_qualify.yml"
staging_adapter = "lotan-ns-dev-staging"   # references trusted [deploy.adapters.<name>]
prod_soak_adapter = "lotan-prod-flux"      # references trusted [deploy.adapters.<name>] (lgw5 verify/soak/rollback)
freeze_on_soak_failure = true
auto_file_fix_bead = true

[repos."tehomio/zaphon".release_pipeline]
archetype = "staged-monorepo"
rc_qualify_workflow = "rc_qualify_zaphon.yml"
staging_adapter = "zaphon-dev-verify"
prod_soak_adapter = "zaphon-prod-soak"
freeze_on_soak_failure = true
auto_file_fix_bead = true

[repos."tehomio/tevel".release_pipeline]
archetype = "continuous-gitops"
prod_soak_adapter = "tevel-post-apply-soak"
freeze_on_soak_failure = true
auto_file_fix_bead = true
```

---

## 7. Two-Layer RC Qualification, Ephemeral RC Sandbox, `dev` Staging & RC Prerelease Tagging

### 7.1 RC Prerelease Tagging Preserving `release.yml` Vault OIDC Posture

- **Tag format:** `v<next>-rc.<N>.<sha7>` (e.g. `v0.19.0-rc.1.ec9bf87`), cut strictly from `refs/heads/main` tip by `.config/mise/scripts/lotan-rc-tag.sh` (mirroring `lotan-nightly-tag.sh`: 40-hex SHA match, `main` tip verification via GitHub API, `RELEASE_HOLD` fail-closed check, monotonic `N` per `<next>`).
- **Workflow (`post-merge` activation): `.github/workflows/rc_qualify.yml`**
  - **Vault OIDC Prerequisite (`tevel` `vault/prod`):** `github-actions-lotan.tf` (`lotan_release_callers`) MUST add `"${local.lotan_workflow}/rc_qualify.yml@${local.lotan_main_ref}"` and be operator-applied in `tehomio/tevel` before triggering `rc_qualify.yml` so Vault admits `workflow_call` to `release.yml` without widening PR-branch trust.
  - Triggers: `workflow_dispatch` (inputs `plan_id`, `head_sha`, `run_agentic_qa`, `run_tier_b`) and `push` to `main` when a qualifying plan is active. Every job guards `if: github.ref == 'refs/heads/main'`.
  - Job 1 (`rc_tag`, `lotan-trusted`): runs `lotan-rc-tag.sh` (`permissions: { contents: write }`), outputs `tag` & `head_sha`.
  - Job 2 (`rc_release`): invokes `uses: ./.github/workflows/release.yml` via `workflow_call` with `tag: ${{ needs.rc_tag.outputs.tag }}` — reusing `release.yml`'s separated build/publish pod boundary, Vault OIDC role `lotan-release`, distroless `lotan-server:<rc-tag>` image push, and provenance attestations with zero PR-branch exposure.
  - Job 3 (`rc_sandbox_layer1`, **`runs-on: ubuntu-latest`**, `timeout-minutes: 20`): runs on `ubuntu-latest` (matching `ci.yml` `server-image`, since `lotan-trusted` runners have no local Docker daemon/DinD sidecar) so it can build and boot the real distroless `lotan-server` container from the RC `linux-amd64` asset + `cmd/lotan-server/Dockerfile`, alongside Postgres `19-alpine`, Dolt, `bd v1.3.4`, unmocked live Playwright, and **Tier A Golden Bug-Bead Deterministic Replay** (`<= 5m` cap).
  - Job 4 (`rc_agentic_layer2`, `timeout-minutes: 15`, runs on minor/solo/asset-touching RCs or `run_agentic_qa=true`): installs pinned `pi` in the job step (`npm install -g @mariozechner/pi-coding-agent@<pinned>` / `mise`), reads dedicated GitHub Actions secret `LOTAN_RC_LLM_API_KEY` (never widening Vault `lotan-release`'s `registry/push`/`buildkit` role), runs context-isolated repo-read-only `qa-breaker` diff-scoped RC QA + **Tier B Golden Bug-Bead Agentic Replay** (`--max-tasks 8 --max-cost-usd 5.0`), bounded strictly to `<= 15m`. Fails closed if `run_agentic_qa=true` and `LOTAN_RC_LLM_API_KEY` is unset; skips cleanly with notice when `run_agentic_qa=false` and credentials are unconfigured (e.g. forks or pre-secret bootstrap).
  - Job 5 (`rc_attest`): assembles `lotan.release.readiness/v1` attestation JSON (`head_sha`, `rc_tag`, `plan_id`, `cycle`, `layer1`, `layer2`, `golden_tier_a`, `golden_tier_b`, `verdict`) and posts to `${LOTAN_HUB_URL}/api/v1/repos/{repoId}/release-qualifications` (fork-safe no-op if secret/URL absent).
  - Prunes older `-rc.*` prerelease GitHub Releases via `CI_REPO=... python3 .config/mise/scripts/release_prune.py --line shachar --kind rc --keep 5` (extended additively without altering `--kind nightly`; prunes prerelease GitHub Releases only and never deletes git tags).

### 7.2 Ephemeral Real-Stack RC Sandbox (Layer 1 Deterministic Matrix, `<= 20m` Cap)

Executed by `.config/mise/scripts/lotan-rc-sandbox.sh` (mirrored locally via `lotan release qualify --layer 1` + Tier-2 `IT-LIVE-05`):
1. **Database upgrade `v(N-1) -> RC`:** Starts fresh Postgres (`postgres:19-alpine`, matching `nightly_tests.yml:108`), boots prior stable `v(N-1)` `lotan-server` to initialize & seed realistic `v(N-1)` rows (`hub_repos`, `hub_drains`, `hub_leases`, `hub_tokens`, `hub_approvals`, `hub_release_train`, `hub_release_prs`), stops `v(N-1)`, starts **RC distroless `lotan-server`** against the same database, and verifies clean forward migration to `v7`, concurrent startup safety (`lotan-71za`), `/healthz == 200`, and 100% row preservation.
2. **Real Dolt + pinned `bd v1.3.4`:** Starts real `dolt sql-server` (`v2.8.6`) + checksum-verified **`bd v1.3.4`** (also bumping `.github/workflows/nightly_tests.yml:162` from `v1.2.2` to `v1.3.4` in Wave 0), creates an epic + child bead + `caused-by` edge, registers a repo on RC `lotan-server`, exercises worker lease claim/heartbeat/release (`lotan-wyzs`), and verifies zero stale assignee residue.
3. **CLI upgrade `v(N-1) -> RC` & rollback drill:** Installs `v(N-1)` `lotan` binary + user assets in private `HOME`, upgrades to RC `lotan` binary (`lotan update --assets-only --user` + `lotan verify --user`), asserts `lotan status --json`, `lotan config --json`, and `lgw5` pre-upgrade snapshot integrity.
4. **Unmocked live Playwright against real RC `lotan-server`:** Runs `HUBUI_LIVE_BASE_URL=http://127.0.0.1:<port> HUBUI_LIVE_TOKEN=<ephemeral-token> mise run hubui:verify:live` (an explicit unmocked Playwright config `internal/hubui/web/playwright.live.config.ts` + `e2e-live/rc-smoke.spec.ts` that never intercepts `/api/v1/*` or replaces `EventSource`, unlike PR CI's mocked `hubui:verify`), verifying real `/api/v1/auth/session` cookie login, zero console/page errors, dotted SPA routes (`#451`), live SSE events (`release-pipeline`, `release-train`, `approvals`), and WCAG 2.2 AA axe-core compliance.
5. **Rate-limited fake forge & `#519` ReleasePRManager check:** Drives a loopback fake GitHub server returning `X-RateLimit-Remaining: 10` / `304 Not Modified` ETags to verify RC `lotan-server` respects backoff (`#492`) and holds the Release Please PR until `ReleaseReadiness` passes.
6. **Tier A Golden Bug-Bead Deterministic Replay (`<= 5m`):** Runs `lotan release golden run --tier deterministic --rc-bin <rc-lotan> --rc-server-bin <rc-lotan-server> --timeout 5m` against every `active` Tier A entry in `.agents/benchmarks/release-regression/`.

### 7.3 Hybrid `tevel` `dev` Staging (`lotan-server-staging`, Ring 0b)

- Required automatically whenever `plan.RequiresStaging == true` (`solo` train OR diff touches `internal/hubstore/migrations.go`, `internal/hubserver/`, `internal/hubui/`, `internal/hubcmd/`, `internal/hubvault/`, or `Dockerfile`).
- Runs exclusively via trusted `--supervisor-config` adapter (`staging_adapter = "lotan-ns-dev-staging"`) executing a non-shell binary/script that deploys `registry.infra.internal.tehom.io/lotan-server:<rc-tag>` into `tevel`'s Kubernetes namespace **`dev`** (managed by Flux Kustomization unit `ns-dev`) against `postgres-dev` (isolated scratch DB `lotan_staging`, isolated Vault `dev` VSO reader, read-only forge permissionset with zero prod Dolt/GitHub write rights), verifies live `/healthz`, auth, SSE, and Hub UI in-cluster ingress, and records `staging_status = "passed"|"failed"` on `hub_release_qualifications`.

### 7.4 Layer 2 Context-Isolated, Repo-Read-Only Release-QA Agent (`<= 15m` Cap)

- Reuses `qa-breaker` persona from `lotan-lgw5` (`role = "review"`, `review_shell` allowlist, `capable` minimum tier floor, repo read-only verified via `git status --porcelain` before/after, ephemeral probes strictly under `mktemp -d "${TMPDIR:-/tmp}/lotan-rc-qa-XXXXXX"`).
- **Strict Context Isolation Contract:** Receives ONLY: (1) `git diff <last-stable-tag>..<rc-head-sha>`, (2) the active `ReleasePlan` risk breakdown & affected OpenSpec requirements, (3) booted RC sandbox endpoint URL + ephemeral probe token, (4) `lotan.release.readiness/v1` output path. Zero author transcripts, PR chatter, or build logs cross the boundary.
- **Max 2 RC Fix-Retest Cycles (`max_rc_cycles = 2`):**
  - On Layer 1 or Layer 2 failure: `ReleasePipelineManager` files a deduplicated repro-first `bug` bead (`labels: ["rc-regression", "defect:repro-required"]`, `caused-by` the plan's target epic(s)), links its ID in `hub_release_qualifications.filed_beads_json`, increments `rc_cycles_used`, and transitions the plan back to `active` so the fix lands on `main` and cuts `rc.<N+1>`.
  - If `rc_cycles_used >= max_rc_cycles` (2) and RC still fails -> transitions plan to `needs_human`, emits `rc-qualification-exhausted` `SupervisorWake`, and halts further automated RC cycles until human intervention or audited `RoleAdmin` waiver.

---

## 8. Golden Bug-Bead Regression Suite (`.agents/benchmarks/release-regression/`)

Extends `internal/bench` and `internal/evalcore` cleanly with **zero breakage** to `lotan.bench.*/v1` schemas or `bench.sqlite` `StoreSchemaVersion = 1`.

### 8.1 Additive `internal/bench` Extensions (`manifest.go`, `executor.go`, `grade.go`)

1. **`Manifest.Kind`** (`toml:"kind"`): optional `"" | "golden" | "release-regression"` (empty preserves exact existing `.agents/benchmarks/golden/bench.toml` decoding).
2. **`Task.Regression *RegressionMeta`** (`toml:"regression"`): optional table validated strictly in `Dataset.checkTask`:
   ```toml
   [regression]
   bead_id = "lotan-ymbx"
   commit_sha = "ec9bf876573ab5e42d7e563567efb42e712ab727" # optional on micro tasks (provenance without violating fixture.ref/dir mutual exclusion)
   escaped_version = "v0.14.7"
   regression_tier = "deterministic"      # "deterministic" (Tier A) | "agentic" (Tier B)
   status = "active"                      # "active" | "graduated"
   graduated_test = ""                    # required non-empty when status == "graduated"
   components = ["hubsupervisor", "defects"]
   risk_weight = 8                        # 1..10, default 5
   created_at = "2026-12-22T00:00:00Z"
   replay_command = ["fixtures/lotan-ymbx/replay.sh"] # dataset-root relative for Tier A; non-escaping argv[0]
   ```
   - `lotan bench validate` validates both `.agents/benchmarks/golden` and `.agents/benchmarks/release-regression` offline (`mise run go:bench:validate` updated to run both).
3. **Fail-Closed `MaxCostUSD` & `TaskFilter` in `bench.ExecOptions` (`internal/bench/executor.go`):**
   - Adds `MaxCostUSD float64`, `TaskFilter []string`, and `RunBudgetExceeded = "budget-exceeded"`.
   - Reuses the fail-closed budget accounting pattern from `internal/skilleval/cost.go:93-152` (`pricing.PriceTable` + `gatedRunner` cancelling unstarted trials when `spent >= MaxCostUSD` or when a model is unpriced under a cap). Zero impact when `MaxCostUSD == 0`.

### 8.2 Two-Tier Execution (`internal/releasegolden/`)

- **Tier A — Deterministic Replay (`tier_a.go`, zero LLM, every RC, `<= 5m` cap):**
  - Selects all tasks with `regression.regression_tier == "deterministic"` and `regression.status == "active"`.
  - Prepares an isolated temp workdir (`fixture.ref` detached worktree for `repo-worktree` tasks, or `fixture.dir` copy for `micro` tasks), resolves dataset-relative `replay_command[0]` against `d.Root` (rejecting any path escaping `d.Root`) while executing with `cmd.Dir` set to the isolated temp workdir, exports `LOTAN_RC_BIN`, `LOTAN_RC_SERVER_BIN`, `LOTAN_RC_VERSION`, `LOTAN_RC_SHA` with scrubbed ambient env, and runs `replay_command` + `expect.outcome.code_graders` under per-task timeout and aggregate `5m` ceiling.
  - Emits `lotan.release.golden.run/v1` (`tier: "deterministic"`, `tasks_total`, `passed`, `failed`, `wall_ms`, `cost_usd: 0`, `results[]`). Any failure fails Layer 1 closed.
- **Tier B — Agentic Replay (`tier_b.go`, `repo-worktree`, minor/solo/asset-touching RCs + full suite nightly):**
  - Refuses exit `2` without `--approve-model-run`.
  - **Deterministic Risk/Recency Slicer (`SelectTierBSlice`):** Ranks every active `regression_tier == "agentic"` task by:
    `priority = risk_weight*10 + (20 if any component matches changedFiles) + recency_bonus(0..15 for age <= 90d)`
    breaking ties by `created_at DESC, task.ID ASC`, selecting top `maxTasks` (RC default `5..8`, `0` = all nightly).
  - Calls `bench.Execute` with `TaskFilter`, `MaxCostUSD` (`$5.00` RC / `$15.00` nightly), `Repeats: 1` on RC (`3` nightly), mounting the RC's bundled skills/personas/workflows over each bug's pinned pre-fix `fixture.ref`, graded exclusively by deterministic `code_graders`. Persists to `bench.sqlite` and emits `lotan.release.golden.run/v1`.
  - **CI Provisioning (`nightly_tests.yml`):** The nightly Tier B Golden job installs pinned `pi`, checks for `LOTAN_RC_LLM_API_KEY`, and **skips cleanly with a warning notice** when the secret is unconfigured so `nightly_tests.yml` never breaks on unconfigured environments or forks (while running strictly with `--approve-model-run --max-cost-usd 15` whenever configured).

### 8.3 Auto-Scaffold & Graduation Feedback Loop (`scaffold.go`, `graduate.go`)

- **Auto-scaffold on every confirmed release bug:** `lotan release golden scaffold --bead <id> --commit <sha40> --escaped <ver> --tier deterministic|agentic --title <t> [--components a,b] [--risk N]` writes a validated `tasks/<bead-id>.toml` + starter replay/grader fixture and immediately runs `bench.Validate`. Wired into `lgw5`'s `.lotan/skills/lotan-defect-retro.md` and `.lotan/skills/lotan-defect-fix.md`. Seeded initially with confirmed `v0.14.7` escapes (`lotan-pnnh`, `lotan-ymbx`, `lotan-71za`, `lotan-wyzs`, `lotan-kaln`).
- **Graduation (`lotan release golden graduate --task <id> --test <symbol>`):** Marks a mature task `status = "graduated"` with `graduated_test = "<pkg.TestName or IT-ID>"` once permanently protected by a fast unit or Tier-1 IT test. Graduated tasks stay validated for traceability while skipping RC runtime budgets permanently.

---

## 9. Ringed Post-Release Promotion & Automatic Train Freeze on Soak Failure

- **Ring 0 (Pre-Stable Gate):** `ring0_rc` (Ephemeral RC Sandbox + Layer 2 `qa-breaker` + Golden Tier A/B) + `ring0_staging` (`tevel` K8s namespace `dev` `lotan-server-staging` for `lotan` solo/migration/UI/server RCs, or `dev-zaphon`/`dev-moloch` in namespace `asherah` for `zaphon`) -> gates stable cut / Release Please PR merge.
- **Ring 1 (Post-Release Production Soak):** Once `#519` `ReleasePRManager` reports `released`, `ReleasePipelineManager` opens a `hub_release_promotions` row (`ring = "ring1_prod_soak"`, `status = "soaking"`) linked to `lotan-lgw5`'s `hub_deploy_soaks` via `prod_soak_adapter`. While Ring 1 is soaking, `ring2_fleet` (workstation `lotan update` / fleet propagation) stays `pending`. On `healthy`, Ring 2 opens and the `ReleasePlan` transitions to `released`.
- **Automatic Train Freeze on Soak Failure:** When Ring 1 soak reports `failed`:
  1. Auto-triggers `lgw5` `rollback_command` via `prod_soak_adapter` (`rolled_back` or `rollback_failed`).
  2. Atomically sets `hub_release_train.release_hold = true`, `mode = "patch-only"`, `hold_reason = "soak failure on <release_tag>: <reason>"`.
  3. Calls `st.FreezeQueuedReleasePlans` transitioning all queued/active plans (`draft`, `awaiting_plan_approval`, `active`, `qualifying`) to `frozen`.
  4. When `auto_file_fix_bead = true`: atomically files and drains a P0/P1 repro-first `bug` bead (`labels: ["defect", "defect:repro-required", "soak-regression"]`, `caused-by` `promo.OriginEpic` via `lgw5` `doltbeads.AddDep`, instructing `lotan release golden scaffold` on resolution).
  5. Emits `ChangeReleasePipeline` + `ChangeReleaseTrain` SSE events, audits `release_promo.soak_failed`, and emits urgent `release-soak-freeze` `SupervisorWake`.

---

## 10. Operator Surfaces: CLI & Hub Web UI

### 10.1 CLI (`internal/cli/lifecycle_release_cmd.go`, `release_pipeline_cmd.go`, `release_golden_cmd.go`)

- `lotan release [--run RUN] [--reason REASON] [--keep-bead] [--remove-worktree]` -> unchanged legacy run teardown.
- `lotan release plan [--hub-repo R] [--local] [--base origin/main] [--component C] [--propose] [--json]` (`lotan.release.plan/v1`).
- `lotan release qualify [--hub-repo R] [--plan ID] [--layer 1|2|all] [--rc-bin P] [--rc-server-bin P] [--approve-model-run] [--max-cost-usd F] [--post] [--json]` (`lotan.release.qualify/v1`).
- `lotan release status [--hub-repo R] [--json]` (`lotan.release.status/v1`).
- `lotan release promote --hub-repo R --plan ID [--note TEXT] [--json]` (`lotan.release.promote/v1`, admin-only).
- `lotan release waive --hub-repo R --qual ID --head-sha SHA --reason TEXT [--json]` (`lotan.release.waive/v1`, admin-only).
- `lotan release golden validate|scaffold|run|graduate [...]` (`lotan.release.golden.*/v1`).

### 10.2 Hub Web UI (`internal/hubui/web/`, owner: `ux-designer`)

- Adds `["releases", "Releases"]` to `REPO_TABS` in `RepoPage.tsx` routing `/repos/:client/releases` to `Releases.tsx`.
- Subscribes to `"release-pipeline"` SSE (`releasePipelineVersion` in `hub.ts`) alongside `releaseTrainVersion`, `releasePRsVersion`, `approvalsVersion`, and `reconnectVersion`.
- Renders: (1) Active Release Plan & Risk/Collision Card with confirmation dialogs for Promote/Freeze, (2) RC Qualification & `ReleaseReadiness` Attestation Panel (Layer 1/2 elapsed vs `20m`/`15m` caps, Ring 0b staging, Golden Tier A/B + cost, cycle count `N/2`, filed beads, Admin-only Waive modal), (3) Ring `0 -> 1 -> 2` Promotion & Soak-Freeze Tracker, and (4) enriched `ServerApprovalCard` in `Supervisors.tsx` for `release-plan-approve` and `release-promote`.
- Verified fail-closed via `mise run hubui:build && mise run hubui:test && mise run hubui:verify` (WCAG 2.2 AA, dark+light, desktop+mobile, zero console errors).

---

## 11. Unified 3-Archetype Multi-Repo Release Model & Concrete Pending Backlog Plan

### 11.1 Unified 3-Archetype Release Model

| Archetype | Reference Repo(s) | Pre-Merge / Planning Gate | Ring 0 Pre-Release Qualification | Stable Release Mechanism | Ring 1 Soak & Ring 2 Rollout |
|---|---|---|---|---|---|
| **`versioned-artifact`** | `tehomio/lotan` (and generic CLI/server artifact repos) | Deterministic risk scorer + `migrations.go` collision detector; server-enforced solo-vs-batch train; risk-tiered `release-plan-approve` | `v<next>-rc.<N>.<sha7>` via `release.yml` (`workflow_call`) -> Ephemeral RC Sandbox (`v(N-1)->RC` PG, Dolt, `bd v1.3.4`, CLI upgrade, unmocked `hubui:verify:live`, Tier A Golden `<=5m`) + Layer 2 `qa-breaker` + Tier B Golden slice (`<=15m`) + `tevel` K8s `dev` `lotan-server-staging` for solo/migration/UI | `#519` `ReleasePRManager` gated on `head_sha`-pinned `ReleaseReadiness` attestation (+ `release-promote` approval on `solo`/major) -> merges Release Please PR -> stable `vX.Y.Z` binaries + container image | Flux updates `lotan-server` in `infra` (`tevel`) -> `lgw5` prod soak probes -> opens Ring 2 workstation `lotan update` rollout; soak failure triggers rollback + `release_hold` + `patch-only` + train freeze |
| **`staged-monorepo`** | `tehomio/zaphon` (6 components: `asherah/moloch`, `asherah/zaphon`, `mods/ae2otel`, `mods/pyroprobe`, `mods/tehomio-link`, `baal`) | Per-component risk scoring (`proto/io/tehom/moloch/`, `rust/crates/moloch/` DB sagas, `rust/crates/zaphon/` auth/OIDC = `solo`; independent mods = `batchable`); cross-repo coupling (`companion_epic`) forces `solo` | Automated + `qa-breaker` qualification against live `dev-zaphon` / `dev-moloch` (`infra/instances/{zaphon,moloch}.dev.toml` via `asherah_deploy.yml`) + component Tier A deterministic replay (`java_e2e_stage1.yml` / `rust_main_integration.yml`) before stable cut | `#519` `ReleasePRManager` gated per-component on `head_sha` attestation -> merges `release-please--branches--main--components--<comp>` 1-at-a-time -> `release_please.yml` invokes component release workflows | Bump PR updates `infra/instances/<slug>.prod.toml` -> `asherah_deploy.yml` (`prod/moloch` remains operator-gated) -> prod soak -> auto-freeze + rollback + `caused-by` fix bead on failure |
| **`continuous-gitops`** | `tehomio/tevel` (Terraform layers `00..50`, Flux/Helm, Ansible hosts, Vault) | Layer-risk Solo-vs-Batch PR trains (`00-network`, `vault/`, `terraform/` state, `ns-*` RBAC/NetPol, `lotan-server` chart = `solo`; isolated app Helm bumps/dashboards = `batchable`) | Pre-merge read-only qualification: `infra_validate.yml`, `terraform plan` / `kustomize build` / `helm template` / `ansible --check` + read-only `qa-breaker` diff blast-radius audit emitting `ReleaseReadiness` attestation on PR `head_sha` (zero Release Please PR) | Direct merge to `main` gated by `ReleasePlan` + `ReleaseReadiness` attestation (+ `release-promote` approval for `solo` infra layers) | `infra_deploy_safe.yml` / Flux reconcile / `hosts_apply.yml` -> Ring 1 post-apply health & alert soak (`lgw5` `DefectsFlow`) -> Ring 2 steady state; soak failure freezes queued `tevel` trains + `deploy_hold` + `release_hold` + forward-fix bead |

### 11.2 Concrete Pending Backlog Solo-vs-Batch Release Plan (All 3 Repos)

#### A. `tehomio/lotan` (Waves 0–7)

| Wave | Release / Target | Contents (Real Bead / PR IDs) | Train Kind & Risk Basis | Migration / IT Impact | Human Gates & Qualification |
|---|---|---|---|---|---|
| **Wave 0** | **`v0.14.8` Patch** | `lotan-pnnh`, `lotan-p6pf`, `lotan-ymbx`, `lotan-wyzs`, `lotan-kaln`, `lotan-71za`, plus bump `nightly_tests.yml:162` `bd` pin `v1.2.2 -> v1.3.4` | **`patch`** (score `<20`, zero migrations, zero proto, pure reliability bugfixes) | None (stays `v4`) | Auto-admitted patch; PR CI + `#507` `v0.14.8` -> prod soak |
| **Wave 1** | **`v0.15.0` Batch Minor** | `lotan-dnvt` (PR `#500`: `agy-fallback-worktree-resolution`) + `lotan-9uvn` (PR `#497`: `hub-post-merge-wedged-surfacing`) | **`batchable`** (disjoint files, zero DB migrations, additive proto fields only, combined score `~35`) | None (`v4`); `+0` Tier-1 ITs | Plan approval (`release-plan-approve`), green CI/verification, auto-release after verification |
| **Wave 2** | **`v0.16.0` Solo Minor** | `lotan-64ns` (PR `#477`: `epic-acceptance-and-scope-integrity`) followed by `lotan-sfys` (`legacy-spec-coverage-backfill`, batchable/patch) | **`solo`** for `64ns` (score `65`: factory-wide merge gate + `workflow="acceptance"` + large diff); `sfys` is pure test/waiver backfill | None (`v4`); `+4` ITs (`IT-HUB-13`, `IT-COND-09..10`, `IT-ISO-06`) | Plan + promote approval for `64ns`, mandatory `lotan skill eval`, prod soak |
| **Wave 3** | **`v0.17.0` Solo Minor** | `lotan-envxj` (PR `#519`: `server-release-please-lifecycle`) | **`solo`** (score `90`: DB migration `v5`, server forge write lifecycle, Hub UI) | **`v5`**; `+1` IT (`IT-HUB-12`) | Plan + promote approval, Postgres `v4->v5` check, `hubui:verify`, prod soak |
| **Wave 4** | **`v0.18.0` Solo Minor** | `lotan-lgw5` (PR `#510`: `closed-loop-qa-escaped-defects`, rebased to `v6`) | **`solo`** (score `110`: DB migration `v6`, `internal/update` + `hubdeploy` blast radius, 4-harness `qa-breaker`, Hub UI) | **`v6`** (rebased from `v5`); `+3` ITs (`IT-HUB-15`, `IT-SUP-09`, `IT-ISO-07`) | Plan + promote approval, `lotan skill eval`, `hubui:verify`, prod soak |
| **Wave 5** | **`v0.19.0` Solo Minor** | **`agentic-release-pipeline` (THIS EPIC)** — risk planner, `v7`, RC Sandbox + `rc_qualify.yml`, Golden Bug-Bead Suite (seeded with Wave 0 bugs), Ringed promotion + soak freeze, CLI + Hub UI `Releases` | **`solo`** (score `105`: DB migration `v7`, `releasetrain`/`hubcloseout` gate, `release.yml` `workflow_call`, `bench` extension, Hub UI) | **`v7`**; `+2` Tier-1 ITs (`IT-HUB-17`, `IT-SUP-11`), `IT-LIVE-04` update, `IT-LIVE-05` add | Plan + promote approval, K8s `dev` staging deploy (`tevel` companion + `vault/prod` OIDC allowlist), live Tier-2 RC sandbox smoke, prod soak |
| **Wave 6 (First Live Dogfood)** | **`v0.20.0` Solo Minor** | `lotan-6yid` (`devops-velocity-self-healing`, rebased to `v8`) | **`solo`** (score `80`: DB migration `v8` auto-verified collision-free by Wave 5 AST detector, server OTLP, Hub UI `Velocity`) | **`v8`** (rebased from `v4`/`v5`); `+2` ITs (`IT-HUB-14`, `IT-SUP-08`) | **Full Wave 5 pipeline live:** `v0.20.0-rc.1` sandbox + K8s `dev` staging + `qa-breaker` + Golden Tier A/B -> `ReleaseReadiness` -> `#519` Release PR -> Ring 1 soak |
| **Wave 7 (Second Live Dogfood)** | **`v0.21.0` Solo Minor** | `lotan-rmmq` (`appsec-review-and-cve-triage`, rebased to `v9`) | **`solo`** (score `120`: DB migration `v9`, Vault/rotation security blast radius, Hub UI `Security`) | **`v9`** (rebased from `v5`/`v7`); `+2` ITs (`IT-HUB-16`, `IT-SUP-10`) | **Full Wave 5 pipeline live:** `v0.21.0-rc.1` sandbox + K8s `dev` staging + `qa-breaker` + Golden Tier A/B -> Admin Plan & Promote approvals -> Ring 1 soak |

#### B. `tehomio/tevel` (Continuous-GitOps Waves)
- **Wave T0 (P0/P1 Security & Stability):** `tevel-n8118` (P0 shell guard RCE — **`solo`**), `tevel-6junz` (P1 Woodpecker token rotation — **`solo`**), `tevel-9jglc` (P1 Woodpecker RBAC — **`solo`**), `tevel-2z1b6j` / `tevel-254tjl` / `tevel-90yi4x` (**`patch`**).
- **Wave T1 (`agentic-release-pipeline` Companion Infra — Solo):** Apply `vault/prod` OIDC caller updates (`github-actions-lotan.tf` & `github-actions-zaphon-moloch.tf`), deploy `lotan-server-staging` in K8s namespace `dev` (Flux unit `ns-dev`) with VSO `secret-registry` + `database` dev role + read-only forge permissionset, and enable `[release_pipeline]` in `lotan-server` Helm chart (prereq for Waves 5–7 live dogfooding).
- **Wave T2 (`tevel-y1ok3r` — Solo Dogfood):** `remove-shachar-references` (live DNS `lotan.prod.rinn.io` + Vault `lotan-release` OIDC cutover) — **`solo`**, qualified via read-only `tf plan` + `kustomize build` + `qa-breaker` diff audit + post-apply soak.
- **Wave T3 (`tevel-rx4lck` + `zaphon-uejm` — Solo Cross-Repo Dogfood):** Authentik Minecraft portal infra coupled with `zaphon-uejm` — **`solo`** via cross-repo coupling trigger; coordinated `dev-zaphon` verify before `tevel` apply & `zaphon.prod.toml` pin.

#### C. `tehomio/zaphon` (Staged-Monorepo Waves)
- **Wave Z0 (Security & Data-Loss Solo Patches in `zaphon-qyk`):** `zaphon-qyk.3` (P1 Moloch ConnectRPC authn), `zaphon-qyk.11` (unauth config PUT), `zaphon-qyk.6` (`replicas=0` self-rollout), `zaphon-qyk.7` (dbmod legacy fallback), `zaphon-qyk.15` (Vault role SA binding) -> **`solo`** per component, gated on `dev-moloch` / `dev-zaphon` soak + Golden Tier A replay before `prod.toml` promotion.
- **Wave Z1 (Batchable Concurrency & Integrity Fixes in `zaphon-qyk`):** `zaphon-qyk.1`, `.2`, `.4`, `.5`, `.8`, `.9`, `.12`–`.14`, `.16`, `.33`, `.35`, `.37`–`.41` -> **`batchable`** per component, serialized 1-at-a-time by `#519` `ReleasePRManager` after `dev-*` qualification.
- **Wave Z2 (Coordinated Prod Promotion of `zaphon-uejm` + `tevel-rx4lck`):** Verify `dev-zaphon` `/tehomio/play*` & Authentik->Discord sync via `qa-breaker`, emit `ReleaseReadiness`, cut `asherah/zaphon` Release Please PR, promote `infra/instances/zaphon.prod.toml` with Ring 1 soak.

---

## 12. Companion Rollout Specifications (`tevel` & `zaphon`)

Filed as companion epics/beads in `tehomio/tevel` and `tehomio/zaphon` at publish time:

### 12.1 `tehomio/tevel` Companion Rollout
1. **Vault OIDC Caller Allowlist (`vault/prod`, explicit prereq before `pkg-post-merge-activation`):**
   - Update `infra/layers/50-platform/terraform/vault/prod/github-actions-lotan.tf` (`lotan_release_callers`) to add `"${local.lotan_workflow}/rc_qualify.yml@${local.lotan_main_ref}"` so Vault OIDC role `lotan-release` admits `rc_qualify.yml` -> `workflow_call` -> `release.yml`.
   - Update `infra/layers/50-platform/terraform/vault/prod/github-actions-zaphon-moloch.tf` (`zaphon-moloch-ci-rw`) to add `rc_qualify_zaphon.yml@refs/heads/main`.
   - Operator-apply `infra/layers/50-platform/terraform/vault/prod/`.
2. **`infra/layers/50-platform/lotan-server-staging/` (New Kustomization + HelmRelease in Kubernetes namespace `dev`, Flux unit `ns-dev`):**
   - Reuses `./infra/layers/50-platform/lotan-server/chart` deployed into Kubernetes namespace **`dev`** (never prod `infra`; note `dev-zaphon`/`dev-moloch` live in namespace **`asherah`**), backed by `postgres-dev` (dedicated DB `lotan_staging` + `database` Terraform `dev` role), OTLP -> `alloy-dev`, read-only sandbox forge token (`github/permissionset`, zero prod write rights), and internal ingress `lotan-staging.dev.rinn.io`.
   - Register mandatory VSO reader/paths under `infra/layers/50-platform/terraform/vault/prod/secret-registry/` so `mise run vault:registry:check` passes cleanly.
   - Driven strictly by trusted `lotan-ns-dev-staging` adapter (never prod Flux `ImagePolicy`).
3. **`infra/layers/50-platform/lotan-server/helmrelease.yaml` + `chart/templates/configmap-supervisor.yaml`:** Enable `[release_pipeline]`, register trusted `[deploy.adapters.lotan-ns-dev-staging]` and `[deploy.adapters.lotan-prod-flux]` (with `lgw5` `verify_command`, `soak_window = "15m"`, `rollback_command`), and configure `[repos."tehomio/{lotan,zaphon,tevel}".release_pipeline]`.
4. **`tevel/.agents/lifecycle.toml`:** Add data-only `[release.pipeline]` (`archetype = "continuous-gitops"`, `solo_prefixes` for `infra/layers/00-network/`, `infra/layers/40-cluster/`, `infra/layers/50-platform/lotan-server/`, `infra/layers/50-platform/vault/`, `ansible/`).

### 12.2 `tehomio/zaphon` Companion Rollout
1. **`zaphon/.agents/lifecycle.toml`:** Add `[release.pipeline]` (`archetype = "staged-monorepo"`, verified real `solo_prefixes = ["proto/io/tehom/moloch/", "rust/crates/moloch/server/", "rust/crates/moloch/db/", "rust/crates/moloch/migration/", "rust/crates/moloch/vault/", "rust/crates/moloch/k8s/", "rust/crates/asherah/oidc/", "rust/crates/zaphon/bin/", "infra/instances/"]`).
2. **`.github/workflows/rc_qualify_zaphon.yml`:** Guarded to `refs/heads/main` (after `tevel` adds it to `zaphon-moloch-ci-rw` in `github-actions-zaphon-moloch.tf`); deploys candidate to `dev-zaphon`/`dev-moloch` (Kubernetes namespace `asherah`), runs deterministic Tier A replay (`rust_main_integration` / `java_e2e_stage1`) + read-only `qa-breaker` diff probe (`<= 15m`), and posts per-component `ReleaseReadiness` attestation gating `#519` `ReleasePRManager` before `prod.toml` promotion.
3. **Seed `.agents/benchmarks/release-regression/`:** Scaffold Tier A entries for `zaphon-qyk.3`, `zaphon-qyk.6`, `zaphon-qyk.11`, and `zaphon-qyk.8`.

---

## 13. Failure Modes, Security/Trust Boundaries, Testing Strategy & `## IT Impact`

### 13.1 Failure Modes & Hard Guards
1. **Stale attestation after late push:** Any commit moving `main`/PR `head_sha` marks prior rows `superseded`; `#519` `ReleasePRManager` and `POST /promote` fail closed (`409 rc-qualification-required`).
2. **Infinite RC fix-retest loop:** Hard cap `max_rc_cycles = 2`; cycle 3 refused, plan transitions to `needs_human` with `rc-qualification-exhausted` wake.
3. **Runaway RC time or LLM spend:** Hard caps `<= 20m` Layer 1 (`<= 5m` Tier A), `<= 15m` Layer 2, `<= 8` Tier B tasks, and fail-closed `MaxCostUSD` stopping unstarted trials immediately on cap or unpriced model.
4. **Untrusted repo attempting command execution or gate bypass:** `[release.pipeline]` in `.agents/lifecycle.toml` is data-only; `[release_pipeline]` in `.agents/lotan.toml` fails exit `2` (`TrustLocalOnly`); `lotan-server` reads adapters exclusively from `--supervisor-config`; `RoleSupervisor` receives `403` on `/promote`, `/waive`, and `/approvals/{id}/decide` (`humanOnlyRoute`).
5. **Soak failure during queued wave:** Atomically rolls back Ring 1 via `lgw5`, sets `release_hold = true` + `mode = "patch-only"`, freezes all queued plans, and drains a repro-first `caused-by` fix bead; `rollback_failed` preserves all holds and escalates `needs-human`.
6. **Concurrent `migrations.go` collisions:** AST detector catches duplicate/non-contiguous `version: N` across open PRs and blocks incompatible merges (`409 migration-version-collision`) before code hits `main`.

### 13.2 Testing Strategy (per `docs/testing.md`)
- **Unit tests (`mise run go:test:race`):** Pure behavior tests across `internal/releaseplan`, `internal/releasetrain`, `internal/hubcloseout`, `internal/hubstore`, `internal/bench`, `internal/releasegolden`, `internal/lifecycleconfig`, `internal/config`, `internal/hubcmd`, `internal/hubsupervisor`, `internal/hubserver`, and `internal/cli` (including legacy `lotan release --run` regression protection).
- **UI verification (`ux-designer`):** `mise run hubui:build && mise run hubui:test && mise run hubui:verify` (Playwright + axe-core WCAG 2.2 AA).
- **Static & skill verification:** `mise run go:bench:validate` (both datasets), `mise run go:adapters:check`, `mise run go:skills:lint`, `mise run repo:lint`, `mise run go:it:audit`, and mandatory `lotan skill eval` (`prepare --affected origin/main`, `run --approve-model-run`, `score --json`) for modified skills.

## IT Impact

Current `main` Tier-1 count: **41** scenarios (`53` after all 5 pending siblings land). Action: **`add` 2 Tier-1 scenarios** (`41 -> 43` on `main`; `55/60` with all siblings — safely under the `60` fail ceiling, zero `time.Sleep`, `<= 15s` each), **`update` 1 Tier-2 scenario**, **`add` 1 Tier-2 scenario**, **`retire` 0**. All IDs are strictly disjoint from `main`, `#519`, `64ns`, `lgw5`, `6yid`, and `rmmq`:

| Action | ID | File | Boundary | SpecRefs / Capabilities Protected |
|---|---|---|---|---|
| `add` | `IT-HUB-17` | `internal/itest/seam_hub_test.go` | `hub` | `openspec/specs/lotan/supervisor-server-actions/spec.md`: deterministic risk scoring & `migrations.go` collision refusal (`409`), server-enforced `solo` train blocking incompatible capability PRs (`409 release-plan-blocked`), `#519` `ReleasePRManager` held until exact `head_sha` `ReleaseReadiness` attestation passes (and re-locked on SHA move), `RoleSupervisor` `403` vs `RoleAdmin` `200` on `/promote` & `/waive` + approval cards, Ring 1 soak failure auto-triggering rollback + `release_hold` + `patch-only` + freezing queued plans + draining `caused-by` fix bead + `release-pipeline` SSE & audit trail |
| `add` | `IT-SUP-11` | `internal/itest/seam_supervisor_test.go` | `supervisor` | `openspec/specs/lotan/cli/spec.md`, `openspec/specs/lotan/configuration/spec.md`, `openspec/specs/lotan/bench/spec.md`: legacy `lotan release --run` alongside `lotan release plan\|qualify\|status\|promote\|waive\|golden`, `.agents/benchmarks/release-regression/` `scaffold`/`validate`/`graduate`, Tier A zero-LLM replay pass/fail against compiled RC binary, Tier B `--approve-model-run` exit-`2` refusal & `--max-tasks`/`--max-cost-usd` cap, local-only `[release_pipeline]` exit-`2` refusal in `.agents/lotan.toml`, and committable `[release.pipeline]` layering |
| `update` | `IT-LIVE-04` | `internal/itest/live/seam_postgres_live_test.go` | `live` | Real Postgres `hubstore` migration `v7` (`hub_release_plans`, `hub_release_qualifications`, `hub_release_promotions`) CRUD, `FreezeQueuedReleasePlans`, `SupersedeOldQualifications`, and `ON DELETE CASCADE` on `DeleteRepo` |
| `add` | `IT-LIVE-05` | `internal/itest/live/seam_rc_sandbox_live_test.go` | `live` | Real-stack Ephemeral RC Sandbox qualification (`openspec/specs/lotan/testing/spec.md`): `v(N-1) -> RC` Postgres forward migration, live Dolt + checksum-pinned `bd v1.3.4`, CLI upgrade verification, and `ReleaseReadiness` JSON emission (`LOTAN_ITEST_LIVE_STRICT=1`) |

**Sealed `internal/itaudit/manifests.go` bindings:**
- `Commands["release"]`: `"it:IT-SUP-11"`
- `ConfigTables["release_pipeline"]`: `TrustLocalOnly`
- `Routes` (all 10 routes under `/api/v1/repos/{repoId}/release-{plans,qualifications,promotions}*`): `{Auth: AuthAdmin, Coverage: "it:IT-HUB-17"}`
- `Plugins`: unchanged (zero new built-in supervisor plugins).
