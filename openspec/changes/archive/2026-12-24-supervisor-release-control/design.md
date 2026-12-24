# Design: Supervisor Release Control

## 1. Who does what

| Part | Role |
|---|---|
| `ReleaseController` (new, `internal/hubsupervisor`) | runs the steps of an approved plan and owns the run state |
| `ReleasePipelineManager` (`lotan-xc5p6`) | plan, qualification and promotion records, unchanged writers |
| `ReleasePRManager`, closeout, `BranchSyncer` (existing) | release PRs, archive and spec sync, branch updates |
| Locked CI jobs (`tevel`, `zaphon`) | operator steps with their own Vault roles |
| Hosts | follow the approved version |
| Supervisor | proposes plans, diagnoses failures, reviews combined changes, can fail or extend a soak |
| Workers | resolve conflicts, write fixes and companion PRs |
| Aaron | approves plans and promotions, answers escalations, can take over |

The supervisor skill keeps its rule "report, never cut". The reason still holds: since 0.14.0 the hub performs every mutation. What was missing is a hub flow that cuts the release, because the hub's `self_release` flow was deferred then.

**Rejected:**
- *The supervisor runs the release with new verbs.* Its sessions are replaced often and it restarts during the release.
- *Extend `ReleasePipelineManager`.* It would mix release records with execution in three repositories, and `lotan-xc5p6` is already large.
- *Port the shell scripts to a host.* It would need an admin token, `kubectl` and `gh` on that host.

## 2. Plan contents

`lotan-xc5p6`'s plan gains a `control` document (`lotan.release.control/v1`), stored with the run and shown on the approval card:

```json
{"items":[{"pr":510,"epic":"lotan-lgw5","coupling":"companion"}],
 "companions":[{"repo":"tehomio/tevel","pr":3598,"kind":"rollout"}],
 "operatorSteps":[{"target":"tevel/tf/vault-prod","after":"rollout"}],
 "hostSettings":[{"repo":"tehomio/zaphon","key":"acceptance.mode","value":"off","minVersion":"0.16.0"}],
 "soakMinutes":120,"databaseRollback":"proven"}
```

- **Coupling is mandatory.** Every item says `none` or `companion`. A plan with an undeclared item cannot be approved. The supervisor proposes the value after checking for changed defaults and new required settings.
- **A companion rollout PR** is written by a worker bead in the rollout repository and holds the settings and any chart change. The hub later adds the image tag to it.
- **Operator steps** name targets from the trusted config only.
- **The approval covers a digest** of this document plus the risk class and migration numbers. If a PR's risk class rises or it gains a migration, the digest changes and a new card replaces the approval.
- **The document is attached** through `POST /api/v1/repos/{repoId}/release-plans/{planId}/control` (`lotan release run attach`). The first one creates the plan's run (one live run per plan). A changed document replaces the contents only until a person's approval is bound to them, and withdraws the pending cards for older contents. After that the hub refuses it (`409 release-contents-approved`): adding a companion or operator step to approved contents takes an admin cancel and a new attach.
- A head that moves through a hub sync, a planned conflict fix or a fix bead keeps the approval, but must pass every gate again.

## 3. Run and steps

Migration (next free number): `hub_release_runs` (`run_id`, `plan_id`, `hub_repo_id`, `attempt`, `state`, `control_json`, `control_digest`, `baseline_json`, `soak_json`, timestamps) and `hub_release_steps` (`step_id`, `run_id`, `attempt`, `seq`, `kind`, `target_repo`, `status`, `external_ref`, `detail_json`, timestamps; unique on `run_id, attempt, seq`). `hub_release_train` gains a nullable `hold_run_id` (§9).

Run states: `preparing`, `merging`, `qualifying`, `awaiting_promotion`, `releasing`, `rolling_out`, `soaking`, `updating_fleet`, `released`, `rolling_back`, `retrying`, `needs_human`, `cancelled`.

**Restart rule:** a step saves its intent before it acts and its result after. On start, the controller looks up what an unfinished step was about to create (PR by branch name, merge by head commit, workflow run by the lookup in §6) and adopts it. No step is repeated without that lookup. A server replaced by its own rollout continues at the same step.

| Step | `lotan` | `zaphon` component | `tevel` |
|---|---|---|---|
| 1. Prepare PRs (§4) | yes | yes | yes |
| 2. Merge planned PRs | yes | yes | yes |
| 3. `main` CI green | yes | yes | yes |
| 4. Qualification (`lotan-xc5p6`) | RC sandbox, staging | dev instances | before step 2, on the PR |
| 5. Promote approval (solo) | yes | yes | before step 2 |
| 6. Release PR, tag, assets, image | yes | yes | no |
| 7. Rollout (§5) | `tevel` PR | instance pin PR | CI apply and Flux |
| 8. Operator steps (§6) | if planned | prod/moloch | operator-only roots |
| 9. Soak (§8) | yes | yes | yes |
| 10. Fleet (§7) | yes | no | no |

An operator step runs where its `after` field says.

**CI rules:** a run that GitHub only holds for approval, or one with no jobs, is rerun once. A real failure wakes the supervisor for a diagnosis.

**Ownership:** when an admin takes over (Phase 1), the controller finishes the step in flight and stops. When the release is returned, it looks up the outside state again before it continues.

**Merge gate:** `hubcloseout.CheckMerge` gains `PlanAuthorization`. A planned PR may merge in `patch-only` when the plan is approved, the digest matches, checks are green, the acceptance gate passes at that head and any required combined-change review passed. The approved plan also satisfies `release_pr_merge = "human"` for the release PR of that run. A major version still needs its own card. A `release_hold` set by a person blocks everything.

## 4. Preparing PRs

1. Closeout stops treating a planned PR as held (`heldByTrain`), so archive, spec sync and branch updates run.
2. On a conflict the hub files one fix bead on the epic branch, `dedup:release:<plan>:<pr>:conflict:<try>`, and drains it. After 2 failed tries it escalates.
3. **Combined-change review:** required when a merge of `main` into the branch had conflicts, or when both sides changed the same Go package, or either side changed a `risk_paths` file. The supervisor's read-only subagent reviews both sides against the merge base and posts a verdict pinned to the head. It looks for behavior neither side had alone, such as a gate that reads data the other side lets its subject edit. A failing verdict files a fix bead.
4. Skill evals, UI checks and acceptance run in their existing places. The Postgres downgrade test is added to `lotan-xc5p6`'s RC sandbox: old, new, old and new server on one database, with no row lost. Its result sets `databaseRollback` to `proven`; otherwise it stays `unproven`.

## 5. Rollout and rollback

**`lotan`:**
1. Wait for the published release, its assets and the image.
2. With a companion PR: add the tag to it by replacing the one line that carries the configured `$imagepolicy` marker, and close Flux's tag-only PR with a comment. Without one: use Flux's PR, after checking that it changes only that line.
3. Merge at the green head. Flux applies it.
4. Verified when the hub itself runs the new version, `/healthz` is good and it has not restarted since. The hub reads this from its own process, so it needs no cluster access. Not verified within 20 minutes is a failed attempt.

**`zaphon`:** merge the generated instance pin PR; `asherah_deploy.yml` deploys it. **`tevel`:** wait for `infra_deploy_safe.yml`, `hosts_apply.yml` and the configured probes (probes are deferred, see section 8).

**Rollback** is one PR that reverts the rollout merge, so the tag and its settings go back together. Host settings the old version would refuse are removed before the host is downgraded (§7). Automatic rollback is not possible when:
- `databaseRollback` is `unproven`;
- an operator step already ran in this attempt; or
- the revert conflicts.

Then the run goes to `needs_human` with the exact state. Fixes for `lotan` itself always go forward on `main`.

## 6. Operator steps in locked CI jobs

1. The hub saves the step as `dispatched` with the hash of a random nonce, then dispatches the target's workflow on `main` with the step id and the nonce. GitHub's dispatch call returns no run id.
2. The job asks for a GitHub OIDC token with audience `lotan-hub` and calls `POST /api/v1/release-steps/{stepId}/claim` with the token as bearer and the nonce in the body.
3. The hub checks the token's signature against GitHub's keys and its `iss` (`https://token.actions.githubusercontent.com`), `aud`, `exp`, `nbf`, `repository`, `ref`, `workflow_ref` and `event_name` (`workflow_dispatch`), and compares the nonce hash in constant time. It checks that the approved digest contains the target, that the release run is at this step and that no one else has taken over the release. Then it moves the step from `dispatched` to `running` in one update, stores the token's `run_id` claim as `external_ref` and answers with the target. Any second claim is `409`.
4. Only then does the job log in to Vault with its own role, bound to that workflow file on `main` and to `workflow_dispatch`.
5. Terraform jobs plan, send the counts and addresses (never values) to the hub, and apply that saved plan. Moloch jobs run the deploy.
6. The job reports the result with an OIDC token whose `run_id` must equal the stored one. The hub also reads that workflow run, so a job that dies is a failed step.
7. A step not claimed within 15 minutes is looked up among the workflow's dispatch runs since the dispatch time. If none is still waiting or running, the step fails and its nonce is void, so a late job cannot claim it. The hub never dispatches the same step twice.
8. These two routes accept only OIDC tokens; hub tokens are refused there, and OIDC tokens everywhere else. `internal/itaudit/manifests.go` gains the auth tier `oidc`.

 A failed operator step is never retried automatically, because it may have partly applied. It goes to `needs_human`.

Targets, workflow names and repositories come from `--supervisor-config`. Without a configured workflow for a target, the run pauses, tells Aaron what to run and continues when he confirms. This keeps releases possible before the companion jobs exist.

**prod/moloch:** `zaphon/docs/moloch.md` describes a coordinated cutover (stop writers, check Vault data, update image and settings together, verify, resume). The job must script all of it. Until `zaphon` ships that job, prod/moloch uses the pause.

## 7. Fleet follows the hub

- The hub stores a fleet target per host group: version, host settings, `generation` and direction. It publishes the new version after the server soak passes.
- It is sent in `RegisterResponse` and as an additive `ConnectResponse` and `SupervisorConnectResponse` message. A host that was offline gets it when it registers.
- Hosts opt in with local-only `[update] follow = "hub"`. It cannot be combined with `auto_update = true`.
- **The hub sends only a version number.** The host downloads that release from GitHub and verifies its checksum as `lotan update` does today. It accepts an older version only when the message is a rollback and the version is one of its own snapshots from `lotan-lgw5`.
- **Host settings** are limited to a list compiled into the client, starting with `acceptance.mode`. They are written to `~/.lotan/repos/<key>/lifecycle.toml` atomically with mode `0600`, keeping other keys.
- **One updater per host:** all loops on a host share one binary. The target is stored in `~/.lotan/fleet-target.json`, and the process holding a lock beside it does the update once per `generation`. Every following loop on the host stops taking leases and marks itself drained there. The update starts when all are drained.
- **Order up:** drain all loops, snapshot, swap the binary, update user assets, restart each loop. The new binary writes the settings that need it after its restart, once every loop on the host runs it, and only then do the loops take leases again. The supervisor restarts itself last, after it sees all local loops on the target.
- **Order down:** drain all loops, remove those settings, then `update.Rollback` from `lotan-lgw5` with the failed version as `BlockedVersion`. Its `hold.json` then refuses the failed version and accepts the retry's higher one. If `failed_rollback` is set, the host stops and escalates.
- **Pinned version:** `update.Apply` picks the newest release today. It gains an exact version, still subject to `hold.json`.
- **Asset PRs:** the host opens them as today. The hub merges one when only asset paths changed, checks are green and every live worker of that repository runs the new version.
- **New asset formats:** a plan item can set `minClientVersion` for a repository. The dispatcher then gives that repository's beads only to workers at that version. This replaces pausing `lotan` by hand.
- The run is `released` when every live host is on the target. Offline hosts are listed as lagging and do not block. A live host that fails to update within 2 hours is an escalation, not a rollback.

**Exception for early hosts:** when a merge to `lotan`'s `main` changes assets that the old worker cannot read, `lotan`'s own worker would wait for the whole server soak. The plan can mark one host group `early`; it gets the version right after the rollout is verified.

## 8. Soak

The hub records a baseline for 60 minutes before the rollout and samples every minute after it.

| Signal | Fails when |
|---|---|
| Service health | 2 failed probes in a row |
| Restarts | the hub starts again after the verified rollout |
| Server log | WARN or ERROR lines above the baseline rate plus a fixed allowance; counted in the hub's own log handler |
| Workers and supervisors | one that was live at the baseline stays gone for 10 minutes without a planned restart |
| Drains | no bead closed or lease completed in a repository that had workable beads for the whole soak |
| Stuck work | stalled, exhausted or overdue runs above the baseline, including acceptance runs past their time limit |
| Alerts | a new alert or defect for the released service |
| Probes | a configured URL or workflow fails (`zaphon`, `tevel`). **Deferred** to `lotan-8fzqm`, approved by the owner on 2026-12-24: until it lands, no release control may be switched on (`lotan-cxpa7.15`) |

- Missing data is never a pass. If a signal cannot be read for 10 minutes, the soak is extended, and after twice its length it escalates.
- The supervisor gets a `release-soak-check` wake at the start, halfway and at the end, and on any borderline signal. It may call `soak extend` (up to twice the planned length in total) or `soak fail`, each with a reason.
- Only the controller writes `healthy`.

## 9. Failure and retry

```mermaid
stateDiagram-v2
    [*] --> attempt
    attempt --> released: every step passes
    attempt --> rolling_back: failure after rollout
    attempt --> fixing: failure before rollout
    rolling_back --> fixing: rollback verified
    rolling_back --> needs_human: rollback impossible or failed
    fixing --> attempt: fixes merged, attempts used < 3
    fixing --> needs_human: attempts used = 3, or a stop rule
```

- An attempt is one pass from the merge step to a passed soak. Conflict tries, one CI rerun and soak extensions do not count.
- The supervisor diagnoses the failure and files fix beads linked `caused-by` to the plan's epic.
- After a failed soak, `lotan-xc5p6`'s freeze sets `release_hold` and `hold_run_id`. Only that run's fix PRs and release PR may pass. Every call to `POST …/release-train/holds` clears `hold_run_id`, so a hold set or changed by a person has no exception. The exception also needs `updated_by` to be the hub's own actor, because an older server does not know the new column. One function in `internal/releasetrain/gate.go` decides this, and `CheckMerge`, `ReleasePRManager` (`release_prs.go:819`) and the approval path (`supervisor_actions.go:2695`) all use it.
- **A retry goes ahead without asking** when everything merged since the last attempt is a fix PR for this run (plus archive and asset commits), and it adds no migration, companion, operator step or gate change. All gates, qualification and the soak run again. The promote approval then carries over to the new head.
- After success, the hold is lifted and frozen plans return to their previous state. After `needs_human`, they stay frozen until Aaron decides.

**It always stops and asks for:**
- 3 failed attempts;
- a change to a gate or limit: CI workflows, test timeouts, coverage or eval thresholds, budgets, guardrails or waivers, matched by configured `gate_paths` and by the supervisor's diagnosis;
- a waiver;
- anything not in the plan;
- a rollback that is impossible or fails;
- a failed operator step;
- a freeze or hold set by a person.

## 10. Configuration, API, CLI, dashboard and skills

```toml
[repos."tehomio/lotan".release_control]
enabled = true
max_attempts = 3                # 1..3
soak_minutes = 60               # 15..1440
soak_minutes_high_risk = 120
gate_paths = [".github/workflows/**", ".agents/spec-waivers.toml", ".config/mise/**"]
rollout_repo = "tehomio/tevel"
rollout_file = "infra/layers/50-platform/lotan-server/helmrelease.yaml"
rollout_marker = "flux-system:lotan-server:tag"
fleet = true

[repos."tehomio/tevel".release_control.operator_targets."tf/vault-prod"]
workflow = "release_tf_vault_prod.yml"
```

`enabled` requires `[release_pipeline]` for that repository and a forge. Unknown keys and invalid values exit `2` at startup. Repositories cannot set any of this.

| Route | Supervisor token |
|---|---|
| `GET /api/v1/repos/{repoId}/release-runs`, `GET …/{runId}` | allowed |
| `POST /api/v1/repos/{repoId}/release-plans/{planId}/control` (attach the control document) | allowed |
| `POST …/release-runs/{runId}/reviews` (combined-change verdict) | allowed |
| `POST …/release-runs/{runId}/soak` (`extend` or `fail`) | allowed |
| `POST …/release-runs/{runId}/resume`, `…/cancel`, `…/steps/{stepId}/confirm` | human only |
| `POST /api/v1/release-steps/{stepId}/claim`, `…/result` | GitHub OIDC only |

All but the reads also obey the release owner.

- **CLI:** `lotan release run status|attach|soak|review|resume|cancel|confirm`. `lotan supervisor self-release run` refuses when the hub controls that repository's releases.
- **Dashboard:** the Releases tab from `lotan-xc5p6` gains the run's steps, attempt count, soak signals and lagging hosts. The plan card shows companions, operator steps, host settings and a clear warning for Terraform roots ("any planned change will be applied, including deletions").
- **Skills:** `lotan-supervisor-self-release` becomes the release skill under the same plugin key: propose a plan, review combined changes, diagnose, judge soaks, report. `lotan-supervisor-closeout` and `lotan-supervisor` point to it. The hub sends `release-run` wakes: `plan-needed`, `review-needed`, `step-failed`, `soak-check`, `needs-human`, `resumed`.
- **Handover:** on connect, the hub replays the current run and any open wake to the supervisor. A new session starts from `lotan release run status --json`.

## 11. Companion work

Filed as epics in the other repositories at publish and blocked on this one where noted.

**`tevel`:**
1. `actions: write` for the `lotan-server` permission set (Aaron applies `vault/prod`).
2. One workflow and Vault role per operator-only root, and one for destructive `homelab`, `dns` and `buckets` plans. `gha-trusted` gains nothing.
3. Network access from `tevel-trusted` runners to the hub API, if it is missing.
4. `release_control` in the `lotan-server` chart and values, shipped with the image that knows it.

**`zaphon`:**
1. The scripted prod/moloch cutover workflow and its Vault role.
2. `release_control` probes for each component.

## 12. Failure modes

| Case | Behavior |
|---|---|
| Hub restarts in any step | lookup, then adopt or repeat (§3) |
| GitHub rate limit or outage | the step waits; the soak treats it as missing data |
| Flux does not apply | not verified after 20 minutes: failed attempt; the rollback PR is still opened |
| The hub is down after its rollout | it cannot roll itself back. The supervisor sees the lost connection for 10 minutes and escalates locally with the revert command. This stays a manual step. **Deferred** to `lotan-uwhsg`, approved by the owner on 2026-12-24: until it lands, no release control may be switched on (`lotan-cxpa7.15`). |
| Supervisor offline | fixed steps continue; a needed review or diagnosis waits 30 minutes and then escalates |
| Two servers during a rolling update | steps take a row lock with the instance id and expire after 2 minutes |
| Flux reopens its PR after a rollback | the hub closes it while the version is held |
| Forged claim call | the OIDC or nonce check fails with `401`; no target is released |

## 13. Testing

Unit tests cover the step table for each repository type, adoption after a crash at every step boundary, digest changes, the hold exception, retry rules, each soak signal, claim validation with a test key set, and host order up and down. The six events in "Live evidence" become named test cases. The dashboard uses `hubui:test` and `hubui:verify`. Changed skills need `lotan skill eval` with cases for each wake.

## IT Impact

Tier 1 has 48 scenarios and reaches 60, its limit, with the epics planned before this one. So two are added: `IT-HUB-24` is the hub follow journey, split out of `IT-HUB-03` to keep that scenario inside its budget.

| Action | ID | Protects |
|---|---|---|
| `add` | `IT-HUB-21` | a `lotan` run from approved plan to `released` with a fake forge; a server restart mid-rollout without a repeated step; a failed soak, rollback, retry through the hold and success; an operator step claimed once; the `lotan release run` verbs and the refused local self-release |
| `update` | `IT-HUB-12` | the approved plan replaces the release PR card, except for a major version |
| `add` | `IT-HUB-24` | a worker follows the hub's version target, up and down; it was a leg of `IT-HUB-03` and left it because it restarts the hub and swaps the worker's binary twice, which took most of that scenario's budget on a slow runner |
| `update` | `IT-LIVE-04`, `IT-LIVE-05` | the migration on Postgres; the old-new-old-new database test |

Spec bindings: `supervisor-server-actions`, `configuration`, `cli` and `web` requirements to `IT-HUB-21`, with modified ones to `IT-HUB-12`; `worker` to `IT-HUB-24`. No waivers. The two `testing` requirements (the integration journey and the database rollback) are edited directly in the main spec, without a delta, because the journey text is longer than the strict delta validation allows. The `supervisor-server-actions` requirements `lotan-cxpa7.25` adds (cancel and resume, rollback, holds, admin escape and unfreeze) are deliberately bound to unit tests in `internal/hubserver` and `internal/hubsupervisor`, not to an IT.
