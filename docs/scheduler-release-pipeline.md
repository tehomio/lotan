# Release Pipeline & Golden Bug-Bead Qualification

Lotan's agentic release pipeline gates stable releases between "PRs merged to `main`" and production rollout using deterministic risk scoring, AST-based migration-collision detection, a two-layer Release Candidate (RC) qualification gate, a two-tier Golden Bug-Bead Regression Suite, and ringed post-release promotion with automatic train freeze on soak failure.

## 1. Three-Archetype Release Model

Every repository opts into one of three archetypes via data-only `[release.pipeline]` in `.agents/lifecycle.toml` and trusted server policy in `--supervisor-config`:

| Archetype | Reference Repo | Pre-Merge Planning Gate | Ring 0 Qualification | Stable Cut | Ring 1 Soak & Ring 2 Rollout |
|---|---|---|---|---|---|
| `versioned-artifact` | `tehomio/lotan` | Risk scorer + AST `migrations.go` collision gate + solo-vs-batch train | `v<next>-rc.<N>.<sha7>` via `rc_qualify.yml` -> `release.yml` (`workflow_call`) -> Ephemeral RC Sandbox (`<=20m`) + Layer 2 QA/Golden Tier B (`<=15m`) + optional Ring 0b `staging_adapter` | `ReleasePRManager` gated on `ReleaseReadiness` attestation at `head_sha` or `main` tip (`base_sha` for manifest/changelog-only PRs) (+ `release-promote` for `solo`/major) | Ring 1 prod soak -> opens Ring 2 fleet rollout; soak failure rolls back, engages `release_hold` + `patch-only`, freezes queued plans, and drains a `caused-by` fix bead |
| `staged-monorepo` | `tehomio/zaphon` | Per-component risk scoring + cross-repo `solo` coupling | Component `dev` deployment + deterministic Tier A + read-only `qa-breaker` diff probe | Per-component `ReleasePRManager` serialized 1-at-a-time after `head_sha` attestation | Prod bump PR -> Ring 1 prod soak -> auto-freeze + rollback on failure |
| `continuous-gitops` | `tehomio/tevel` | Layer-risk solo-vs-batch PR trains | Read-only pre-merge plan/template/check + diff blast-radius `qa-breaker` attestation on PR `head_sha` | Direct merge to `main` gated by `ReleasePlan` + attestation | Post-apply Ring 1 soak -> auto-freeze + `deploy_hold` + forward-fix bead on failure |

## 2. Deterministic Risk Scoring & `migrations.go` Collision Gate

`internal/releaseplan` scores every candidate PR or epic deterministically (stdlib only) into one of three train kinds persisted in `hub_release_plans`:

- **`patch`** (score `< 20`, zero solo triggers, patch-safe): auto-admitted and auto-released after a passing RC qualification.
- **`batchable`** (score `< 50`, zero solo triggers): requires `RoleAdmin` approval of `release-plan-approve` before opening the capability window, then auto-releases on green RC.
- **`solo`** (score `>= 50` or any solo trigger: DB migration, `proto/`, security/auth/Vault/sandbox/deploy/update paths, cross-repo coupling, major/breaking change): requires both `release-plan-approve` AND `release-promote` approvals, and, by default, triggers Ring 0b staging (see [`staging_required_for`](#staging_required_for-tokens)).

For Go repositories with `internal/hubstore/migrations.go`, `releaseplan.DetectMigrationVersions` parses `var migrations = []migration{...}` via `go/parser` + `go/ast` and refuses a duplicate migration version, a version main already has, or one two candidates both add with HTTP `409 migration-version-collision`. A gap is allowed: the hubstore runner applies each version by its own `schema_migrations` row, so a version may stay reserved for a change that lands later (for example `hub_deploy_auth` is v12 whether or not v11 exists yet) and that change may fill it after higher versions are live. While an active `solo` plan or in-flight RC is active, incompatible capability merges are refused with HTTP `409 release-plan-blocked`.

## 3. Configuration & Trust Boundaries

### Committable Data-Only Lifecycle Table (`.agents/lifecycle.toml`)

Layered `Core -> Global -> Repo -> HomeLocal`, strictly data-only (zero commands, URLs, or secrets; never executed by `lotan-server`):

```toml
[release.pipeline]
archetype = "versioned-artifact"
deterministic_timeout_minutes = 20   # hard ceiling: 1..20
agentic_timeout_minutes = 15         # hard ceiling: 1..15
max_rc_cycles = 2                    # hard ceiling: 1..2
staging_required_for = ["solo", "migration", "ui"]
golden_dataset_dir = ".agents/benchmarks/release-regression"
tier_a_timeout_minutes = 5           # hard ceiling: 1..5
tier_b_max_tasks = 8                 # hard ceiling: 1..8
tier_b_max_cost_usd = 5.0            # hard ceiling: >0..25.0

[release.pipeline.risk_paths]
solo_prefixes = ["internal/hubstore/migrations.go", "proto/", "internal/hubvault/", "internal/hubdeploy/", "internal/sandbox/", "internal/update/"]
solo_tokens = ["auth", "vault", "sandbox", "migration", "deploy", "update"]
migration_files = ["internal/hubstore/migrations.go"]
proto_files = ["proto/lotan/hub/v1/hub.proto"]
```

#### `staging_required_for` tokens

`staging_required_for` decides `requires_staging` (Ring 0b) of a plan:

- **Omitted** (no layer above Core sets it; the core value is only a marker for "omitted"): the built-in default applies. Staging is required for a `solo` train or when the change touches a hub surface (`internal/hubserver/`, `internal/hubui/`, `internal/hubcmd/`, `internal/hubvault/`) or a `Dockerfile`/`Dockerfile.*`.
- **`[]`** set explicitly by a global, repo or home-local layer: staging is never required and no staging waiver is needed. `tehomio/lotan` has no staging environment and sets this.
- **A non-empty list**: staging is required exactly when one listed token matches; nothing else requires it.

| Token | Matches |
| --- | --- |
| `solo` | the train kind is `solo` (any solo trigger or a score `>= 50`) |
| `migration` | a database migration or a migration version collision |
| `ui` | a hub server, UI, command or vault surface, or a Dockerfile |
| `proto` | a proto wire contract |
| `security` | a security, auth, vault or deploy surface |

Tokens are case-insensitive; an unknown token matches nothing. The list never changes the train kind, score or approvals. The hub does not read repository files: `lotan release plan` sends the resolved list as `stagingRequiredFor` (absent or `null` keeps the default, `[]` disables staging). It is one policy per plan, applied to every candidate, the aggregate and the migration-collision override of the plan. The same list is applied by `lotan release plan --local` and the `release qualify` QA brief.

### Local-Only CLI Defaults (`~/.lotan/config.toml`)

Top-level `[release_pipeline]` (`golden_model`, `golden_tier`, `golden_max_cost_usd`, `rc_sandbox_image`, `hub_repo_id`) is strictly local-only and refused with exit code `2` if present in a committed `.agents/lotan.toml`.

### Trusted Server Config (`lotan-server --supervisor-config`)

`lotan-server` reads server-side release-pipeline enforcement and deploy/soak adapters exclusively from `--supervisor-config` (`[release_pipeline]` and `[repos."<id>".release_pipeline]`). Startup fails closed with exit code `2` on unknown keys, caps exceeding `20m`/`15m`/`2` cycles, unknown adapter references, or `enabled = true` without a configured server forge.

`[repos."<id>".release_control]` follows the same rules and is read only from this file; a repository's own files never reach it. `enabled = true` needs `[release_pipeline]` for that repository and a server forge. Out-of-range values (`max_attempts` outside `1..3`, `soak_minutes` outside `15..1440`), a `fleet = true` on a repository whose archetype is not `versioned-artifact`, a malformed rollout location or operator target, and an operator target name that two repositories define differently all exit `2`, naming the key. Operator targets are claimed by name: each `operator_targets."<name>"` takes a `workflow` (a file name; without one the run pauses for a person to confirm the step), a `repo` (default: the table's own `owner/name` key) and a `ref` (default `main`). With any repository enabled, `lotan-server` runs the release controller, serves the release run routes, and verifies GitHub Actions OIDC tokens on the step claim and result routes against GitHub's published keys. The soak measures the hub's own `/healthz`, boot id, WARN and ERROR log rate, live workers and supervisors, drain progress, stuck work, active defects and any configured URL or workflow probes under `[repos."<id>".release_control.probes."<name>"]` (required by default for `staged-monorepo` and `continuous-gitops` unless `require_probes = false`).

**Upgrade and rollback (`lotan-server >= 0.26.0`).** The `[repos."<id>".release_control]` table — including `require_probes`, `[repos."<id>".release_control.probes."<name>"]` (`url`, `workflow`, `repo`, `ref`), and `[repos."<id>".release_control.operator_targets."<name>"]` — is only understood in full by `lotan-server >= 0.26.0`. Add these keys to `--supervisor-config` only after `0.26.0` is settled (deployed and soaked), and remove them before rolling back to a version `< 0.26.0`, because unknown keys stop `lotan-server` with exit code `2` on older versions.

## 4. Two-Layer RC Qualification & `.github/workflows/rc_qualify.yml`

Push-triggered runs of `.github/workflows/rc_qualify.yml` on `main` are gated behind the repository variable `LOTAN_RC_QUALIFY_ON_PUSH == 'true'`: when unset (or any other value), `rc_tag` and every downstream job (`rc_release`, `rc_sandbox_layer1`, `rc_agentic_layer2`, `rc_attest`, `rc_prune`) are skipped cleanly so the run never tags, builds, attests, prunes, or fails. `workflow_dispatch` on `refs/heads/main` always runs regardless of `LOTAN_RC_QUALIFY_ON_PUSH`. Activation sequence: apply the `tehomio/tevel` Vault change adding `rc_qualify.yml@refs/heads/main` to `lotan_release_callers`, verify with one `workflow_dispatch` run, then set `LOTAN_RC_QUALIFY_ON_PUSH=true`.

1. **RC Tag & Build (`rc_tag` -> `rc_release`):** `.config/mise/scripts/lotan-rc-tag.sh` cuts `v<next>-rc.<N>.<sha7>` strictly at `refs/heads/main` tip (respecting `RELEASE_HOLD`), then invokes `.github/workflows/release.yml` via `workflow_call`, preserving `release.yml`'s Vault OIDC `lotan-release` and separated build/publish pod boundary. Older RC GitHub Releases are pruned by `release_prune.py --line shachar --kind rc --keep 5` (never deleting git tags).
2. **Layer 1 Deterministic RC Sandbox (`rc_sandbox_layer1`, `ubuntu-latest`, `<= 20m`):** `.config/mise/scripts/lotan-rc-sandbox.sh` runs:
   - `v(N-1) -> RC` Postgres forward migration in the real distroless `lotan-server` container + concurrent startup race check (`lotan-71za`);
   - Real `dolt sql-server` (`v2.8.6`) + checksum-pinned `bd v1.3.4` tracker and worker lease cycle (`lotan-wyzs`);
   - `v(N-1) -> RC` CLI asset upgrade and `lotan verify --user`;
   - Unmocked live Playwright verification (`mise run hubui:verify:live`) against the running RC container, started with a `--supervisor-config` that enables `[release_pipeline]` and the loopback fake forge as its server forge (the suite's release-plan journey answers `409 release-pipeline-disabled` otherwise);
   - Loopback rate-limited fake forge (`X-RateLimit-Remaining`, `304` ETags);
   - **Tier A Golden Bug-Bead Deterministic Replay** (`lotan release golden run --tier deterministic`, zero LLM, `<= 5m`). Replays run with a scrubbed environment (scratch `HOME`, no `MISE_*`), so the sandbox puts the real tool directories from `mise bin-paths` first on `PATH`; a mise shim would refuse the checkout's untrusted `mise.toml` there.
3. **Layer 2 `qa-breaker` Agentic QA & Tier B Golden Slice (`rc_agentic_layer2`, `<= 15m`):** Installs pinned `pi` and reads `LOTAN_RC_LLM_API_KEY`, failing closed when `run_agentic_qa=true` or `run_tier_b=true` without credentials and skipping cleanly with a notice otherwise. Boots the RC `lotan-server` against an ephemeral scratch database with an ephemeral probe token and runs `lotan release qualify --layer 2 --approve-model-run --rc-endpoint-url <url> --rc-probe-token-file <file> --max-tasks 8 --max-cost-usd 5.0`, executing:
   - The context-isolated, repo-read-only, diff-scoped `qa-breaker` RC QA agent (`internal/releaseqa`) targeting `git diff <last-stable-tag>..<rc-head-sha>`, active `ReleasePlan` risk, and affected OpenSpec requirements against the booted RC (`git status --porcelain` verified unchanged before/after, ephemeral probes under `${TMPDIR:-/tmp}/lotan-rc-qa-XXXXXX`);
   - The Tier B Golden Bug-Bead agentic slice (`internal/releasegolden`), folded into `golden_tier_b` (`skipped` on an empty selection, never passing Layer 2 without a passing `qa-breaker` verdict).
4. **Attestation (`rc_attest`):** Emits `lotan.release.readiness/v1` pinned to `head_sha`. Under release control, the hub reads the `rc_qualify_workflow` run (`rc_qualify.yml` by default for `versioned-artifact`) at `main`'s tip through its server forge — counting only a completed `push` or `workflow_dispatch` run on the default branch whose `rc_sandbox_layer1` and `rc_attest` jobs succeeded, recording failed runs as failed, reading `database_rollback` (`proven`/`unproven`, default `unproven`) from the `rc-sandbox-report` artifact, adopting an existing non-waived row for the plan, and never overwriting waived rows — so no hub token is needed in GitHub. `POST /api/v1/repos/{repoId}/release-qualifications` remains available for manual or external posting. Superseding prior qualifications happens only against a qualified SHA; a Release Please PR is accepted on its own `head_sha` qualification or on a passed qualification of its `base_sha` when that base is `main`'s tip and the PR changes only `.release-please-manifest.json` and the changelog resolved from `release-please-config.json` at the base commit (anything else fails closed). Up to `max_rc_cycles = 2` failed RC cycles file repro-first bug beads before escalating `needs_human` with an `rc-qualification-exhausted` wake.

## 5. Operator CLI, Hub APIs & Hub Web UI

### CLI (`lotan release`)

Legacy run teardown (`lotan release [--run RUN] [--reason REASON] [--keep-bead] [--remove-worktree]`) is preserved (a run leased from lotan-server hands its lease back to the hub instead of calling `bd release`; see [hub-worker mode](scheduler-web.md)) alongside six release-pipeline sub-verbs emitting `lotan.release.*/v1` JSON under `--json`:

- `lotan release plan [--local | --propose] [--hub-repo R] [--base origin/main] [--component C] [--json]`
- `lotan release qualify [--hub-repo R] [--plan ID] [--layer 1|2|all] [--rc-bin P] [--rc-server-bin P] [--base REF] [--rc-endpoint-url URL] [--rc-probe-token T | --rc-probe-token-file P] [--readiness-out P] [--approve-model-run] [--max-cost-usd F] [--post] [--json]`
- `lotan release status [--hub-repo R] [--json]`
- `lotan release promote --hub-repo R --plan ID [--head-sha SHA] [--note TEXT] [--json]` (admin only)
- `lotan release waive --hub-repo R --qual ID --head-sha SHA --reason TEXT [--json]` (admin only)
- `lotan release golden validate|scaffold|run|graduate [...]`

### Hub HTTP APIs & RBAC

All 10 routes under `/api/v1/repos/{repoId}/release-{plans,qualifications,promotions}*` publish `release-pipeline` SSE events (`ChangeReleasePipeline`, zero `hub.proto` changes). `POST .../release-plans/{planId}/promote` and `POST .../release-qualifications/{qualId}/waive` are `humanOnlyRoute` endpoints: `RoleSupervisor` tokens receive HTTP `403` with an audited `api.request` denial in `hub_action_audit`.

### Hub Web UI (`Releases` Tab)

The per-repository **Releases** tab (`/repos/:client/releases`) subscribes to `release-pipeline` SSE and displays the active Release Plan risk/collision card, RC Qualification & `ReleaseReadiness` attestation panel (with confirmation dialogs for Promote/Freeze/Waive), and Ring `0 -> 1 -> 2` promotion/soak-freeze tracker. The **Supervisors** screen renders enriched `release-plan-approve` and `release-promote` approval cards.

## 6. Release Control Merge Authority (`supervisor-release-control`)

With release control enabled for a repository (`[repos."<id>".release_control]`, wired by the release controller), an approved plan is the merge authority for what it names. The rules live in `internal/releasetrain` and every merge path shares them: `hubcloseout.CheckMerge`, closeout, the `BranchSyncer` and the `ReleasePRManager`.

- **Plan authorization:** a PR the approved plan names merges in `patch-only` without `override` only while the plan is approved, the approved digest still matches its current contents, checks are green at the head, the acceptance gate passes at that head and any required combined-change review passed at exactly that head. Other `feat:` PRs stay held. Closeout no longer treats a planned PR as held: it archives, syncs and readies it, and leaves the merge to the release run, which merges in plan order.
- **Release PR:** the approved plan replaces the `release-pr-merge` card for the run's own patch or minor Release Please PR, even with `release_pr_merge = "human"`. The merge audit records `authority: release-plan`. A major release still raises its card.
- **Run-scoped hold:** a hold the hub set for a failed soak names its run in `hub_release_train.hold_run_id`. Only that run's fix PRs and its release PR pass it, and only while `updated_by` is the hub's own actor. A hold set or changed by a person admits nothing: every `POST .../release-train/holds` clears `hold_run_id`. The hub's merge route, the closeout and supervisor flows' merges and the `release-pr-merge` and `renovate-merge` approval paths apply the same check (`releasetrain.CheckHold`) and the plan's authorization.
- **Hub API:** the release run routes, the soak and review routes and the `oidc` tier for operator steps are listed in [the web reference](./scheduler-web.md#server-backed-supervisor-actions). A healthy `soak-result` is refused for a repository under release control.
- **Conflict beads:** a planned PR that conflicts with its base gets one drained fix bead per try, labelled `dedup:release:<plan>:<pr>:conflict:<try>` and filed under the epic when the head is `epic/<id>`. After 2 tries that do not resolve it, the syncer sends a `release-conflict-escalated` wake to a person.
- **Combined-change review:** a review is required when a sync of the base had conflicts, when both sides changed the same Go package, or when either side changed a `risk_paths` file (migrations, proto, security surfaces). A failing verdict files one drained fix bead per head (`dedup:release:<plan>:<pr>:review:<sha>`).

## 7. Release Runs (`supervisor-release-control`)

With release control enabled, the hub's `ReleaseController` (`internal/hubsupervisor`) runs every approved plan as a persisted release run (`hub_release_runs`, `hub_release_steps`) for all three archetypes, using the step table of `internal/releasecontrol`.

- **Contents and approval:** the plan's `lotan.release.control/v1` document is stored with its run (`ReleaseController.AttachControl`). The run starts only once an approval covers the digest of those contents, the risk class and the migrations. That approval is either the plan's own card, when it pinned the current digest (the card shows `control` and `control_digest`), or a `release-control-approve` card a person approves. When the digest changes later, the run starts no step and merges nothing until a person approves a new card that lists the changes.
- **Restart rule:** a step saves its intent before it acts and its result after. After a restart, a returned release or a resume, the controller looks up what an unfinished step was about to do before it acts again. It finds a merged PR by number, a revert PR by its branch `lotan-release/<run>/attempt-<n>/rollback`, a workflow run by its dispatch time and a fleet target by its version. The hub keeps fleet targets in memory, so when a restart lost one the controller publishes it again at its stored generation, and an early group's rollback goes out above every generation its hosts already acted on; fleet progress that stays unreadable still escalates at the fleet update timeout. Steps take a row lock with the server's instance id, so two servers during a rolling update never run the same step.
- **Ownership:** while an admin owns the release, the step in flight finishes and is recorded, and no new step starts. Once the release is returned, the controller looks up the outside state again before it continues.
- **Steps:** prepare (conflict beads, combined-change reviews), merge in plan order on the plan's authority, `main` CI (a run GitHub holds for approval or with no jobs is rerun once), qualification (ingesting `rc_qualify_workflow` at `main`'s tip via the server forge, default `rc_qualify.yml` for `versioned-artifact`, adopting non-waived rows and never overwriting waived ones) and promotion from the `lotan-xc5p6` records, the release and its assets and image, rollout, operator steps, soak, and fleet. A `continuous-gitops` plan is qualified and promoted on its PR before the merge.
- **Rollout:** a `versioned-artifact` release replaces the `rollout_marker` line of `rollout_file` with the tag on the plan's rollout companion PR, and closes Flux's tag-only PR with a comment. Without a companion, it merges Flux's PR only when it changes nothing but that line; if that tag-only PR has no checks after a 1-minute grace, the hub pushes one empty commit (at most once per PR, persisted before pushing) to start them, keeping the 1-hour merge timeout as fallback. The rollout is verified from inside the hub: the new version, a good `/healthz` and no restart since. If that does not happen within 20 minutes, the attempt fails. A `staged-monorepo` release merges its instance pin PR, and a `continuous-gitops` release follows its apply workflows; both wait for those workflows and the configured probes.
- **Operator steps:** the hub stores the step as `dispatched` with the SHA-256 of a fresh nonce and dispatches the target's workflow once, passing `step_id` and `nonce`. A step that no job claims within 15 minutes, while no dispatch run is waiting or running, fails and its nonce is voided. A target without a workflow pauses the run until a person confirms the step. A failed operator step never retries.
- **Soak:** the baseline is captured before the rollout acts and the soak is sampled every minute (`internal/releasesoak`). Supervisor actions (`ExtendSoak`, `FailSoak`) can only make it stricter. Only the controller records `healthy`, and the pipeline manager refuses soak results for controlled repositories (`ErrSoakControlled`).
- **Failure and retry:** a failure after the rollout opens one PR that reverts the rollout merge, so the tag and its settings go back together. It sets `release_hold` with the run in `hold_run_id` and freezes the other plans. Automatic rollback is skipped when `databaseRollback` is unproven, an operator step already ran, or the revert conflicts; the run then needs a human. The supervisor is woken to diagnose (`release-step-failed`), and fix PRs carry the label `release-run:<run id>`. Once all of them merge, the next attempt starts without asking, provided nothing else landed and no fix touches `gate_paths`, adds a migration or follows a hold a person set. The plan goes back to `active`, and the promote approval carries over to the new head. The run's attempts (at most 3) replace the RC cycle cap. After a release, the run's hold is lifted and the plans it froze return to the states they had.
- **Wakes:** `release-plan-needed`, `release-review-needed`, `release-step-failed`, `release-soak-check`, `release-needs-human` and `release-resumed`, from the `release-run` flow.

## Related

- [Agentic Benchmark & Golden Regression Suite](./scheduler-bench.md)
- [Escaped Defects, QA and Rollback](./scheduler-defects-qa.md)
- [Testing Policy](./testing.md)
