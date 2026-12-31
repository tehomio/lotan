# Release Control

Release control lets `lotan-server` run an approved release plan to the end:
merge the planned pull requests, wait for `main` CI and qualification, cut the
release, roll it out, run the planned operator steps, measure the soak, move
the fleet and, when something fails, roll back and try again. The supervisor
proposes plans, reviews combined changes, diagnoses failures and judges soaks;
the hub runs every fixed step. It builds on the release pipeline
([`scheduler-release-pipeline.md`](./scheduler-release-pipeline.md)), whose
plans, approvals, qualifications and promotions it reuses.

Release control is off by default and is turned on per repository in the
trusted `--supervisor-config`. Repository files cannot set any of it.

## Configuration

```toml
[repos."tehomio/lotan".release_control]
enabled = true                 # needs [release_pipeline] for this repository and a server forge
approval_mode = "per_step"     # "per_step" (default) | "single_gate"
max_attempts = 3               # 1..3
soak_minutes = 60              # 15..1440
soak_minutes_high_risk = 120   # not below soak_minutes
gate_paths = [".github/workflows/**", ".agents/spec-waivers.toml", ".config/mise/**"]
rollout_repo = "tehomio/tevel" # rollout_repo, rollout_file and rollout_marker go together
rollout_file = "infra/layers/50-platform/lotan-server/helmrelease.yaml"
rollout_marker = "flux-system:lotan-server:tag"
fleet = true                   # versioned-artifact only

[repos."tehomio/tevel".release_control.operator_targets."tf/vault-prod"]
workflow = "release_tf_vault_prod.yml"   # empty: the run pauses for a person to confirm

[repos."tehomio/zaphon".release_control]
enabled = false                # staged-monorepo / continuous-gitops require probes unless require_probes = false

[repos."tehomio/zaphon".release_control.probes."asherah-health"]
url = "https://asherah.example.com/healthz"   # GET; 2xx passes, non-2xx or network error fails

[repos."tehomio/tevel".release_control.probes."smoke-check"]
workflow = "soak_probe.yml"    # latest run on ref must be completed with conclusion "success"
repo = "tehomio/tevel"         # optional; defaults to the repository key
ref = "main"                   # optional; defaults to "main"
```

An unknown key, a value out of range, a missing forge or a repository without
`[release_pipeline]` stops `lotan-server` with exit code `2`, naming the key.
The full key list is in
[`scheduler-web.md`](./scheduler-web.md#--supervisor-config).

**Upgrade and rollback (`lotan-server >= 0.26.0`).** The full
`[repos."<id>".release_control]` table — including `require_probes`,
`[repos."<id>".release_control.probes."<name>"]` (`url`, `workflow`, `repo`,
`ref`), and `[repos."<id>".release_control.operator_targets."<name>"]` — is
only understood by `lotan-server >= 0.26.0`. Add these keys to
`--supervisor-config` only after `0.26.0` is settled (deployed and soaked), and
remove them before rolling back to a version `< 0.26.0`, because unknown keys
stop `lotan-server` with exit code `2` on older versions.

Hosts opt in to the fleet version with the local-only `[update] follow =
"hub"`. It cannot be combined with `auto_update = true`; configuration loading
refuses the pair, naming both keys.

## Plan contents and approval

A release run carries the plan's `lotan.release.control/v1` document:

```json
{"items":[{"pr":510,"coupling":"none"}],
 "companions":[{"repo":"tehomio/tevel","pr":3598,"kind":"rollout"}],
 "operatorSteps":[{"target":"tf/vault-prod","after":"rollout"}],
 "hostSettings":[{"repo":"tehomio/zaphon","key":"acceptance.mode","value":"off","minVersion":"0.16.0"}],
 "soakMinutes":120,"databaseRollback":"proven"}
```

- Every item declares its `coupling`, `none` or `companion`. Approving a plan
  with an undeclared item answers `409 undeclared-coupling` naming the item,
  and the card stays pending.
- The approval covers a digest of the document, the items' risk classes and
  their migrations. When the plan's own card did not cover that digest, the
  hub opens a `release-control-approve` card for it. A changed digest (a new
  migration or a higher risk class) stops the run until a person approves the
  new card. The document itself changes only before its approval (below).
- An auto-admitted patch plan is bound without a card only when it names no
  companion, operator step or host setting, and every item is a pull request
  the plan lists (by number, or by its epic for the epic's own branch) that
  scores `patch` with no migration and has no `needs-human` or
  `claim-replication-halted` label. An epic-only item has no score, so it
  always gets a card.
- Operator targets and host setting keys must come from the trusted config.
- `databaseRollback` is `proven` only on evidence: the RC sandbox's
  `pg_downgrade` stage (below). Anything else is `unproven`, and an unproven
  database rollback is never automatic.
- **Single-gate approval mode (`approval_mode = "single_gate"`):** By default
  (`approval_mode = "per_step"`, including an empty `approval_mode = ""`), a
  controlled run asks separately for
  `relplan-*`, `relctl-*` (when not pinned on the plan card), `relprom-*`, and
  any human-gated `release-pr-merge`. With `approval_mode = "single_gate"`, a
  human's approval of `relplan-*` creates a persisted attempt-1 `approval_grant`
  on the **first** controlled run of the plan, bound to the control digest and
  the planned-PR and main head SHAs pinned when the grant binds (when the run
  attaches after plan approval, not at card-click time; if the default-branch
  tip cannot be read at bind, no grant is created and the run falls back to
  `per_step`). That grant automatically
  authorizes `relctl-*`, `relprom-*`, and non-major `release-pr-merge` end to
  end (each auto-approval is audited with the grant's `plan_approval_id` and
  `approved_by`). If any earlier controlled run of the same plan already exists
  (cancelled, failed, or completed, with or without a grant), later runs take
  the `per_step` path with no grant. When `relplan-*` was approved before control contents were
  attached (unpinned), `single_gate` auto-binds only contents limited to the
  plan's listed items with no companions, operator steps, host settings, early
  host group, or `needs-human` / `claim-replication-halted` labels; anything
  beyond what the person saw falls back to `per_step` binding (auto-binding an
  eligible patch plan without creating a grant, or opening an explicit `relctl-*`
  card). Major
  Release Please PRs still require an explicit human `release-pr-merge` card.
  The grant fails closed (atomically transitioning `succeeded -> cancelled`,
  audited as `release_run.grant_revoked`) and never self-heals if RC
  qualification fails, soak breaches, any new commit on a planned PR after the
  grant binds (including run-made fix commits) or on the default branch
  invalidates an approved head SHA (checked against the bind tip before each of
  the run's own merges, advancing only to the run's own merge result, checked
  against live default-branch tip during main CI, and checked against the
  default-branch tip and Release PR base before promotion and release PR merge;
  a transient forge error reading the tip holds or opens the card without
  revoking), a planned PR gains a guarded label (`needs-human` or
  `claim-replication-halted`) after bind before merging, the
  control digest mutates, or a human
  rejects a `relctl-*`, `relprom-*`, or `release-pr-merge` card (for
  `release-pr-merge`, any rejection for the same component since the grant was
  approved revokes conservatively); after
  invalidation, all subsequent gates — including every Release Please PR for the
  plan, even when `release_pr_merge = "auto"` — open explicit human approval
  cards, and no later run of that plan ever binds a `single_gate` grant.
  Auto-admitted patch plans without a human `relplan-*` card do not receive a
  single-gate grant. An epic item that has no open PR when the grant binds has
  no pinned head: later commits there are not checked as planned-PR drift, and
  are covered by the default-branch tip check once they merge.

**Attaching the document.** An approved plan without a run wakes the
supervisor `release-plan-needed`. The supervisor proposes the contents and
attaches them, and a person approves the contents card:

```bash
lotan release run attach --plan PLAN_ID --control-file contents.json --hub-repo tehomio/lotan --json
```

The verb posts `{"control": <document>}` to
`POST /api/v1/repos/{repoId}/release-plans/{planId}/control`. A supervisor
token may attach within its repositories, and the release owner is obeyed. The
hub decodes the request strictly and validates the document against the
trusted config (`400` with the `releasecontrol` code, for example
`unknown-operator-target`). An undeclared coupling is stored and blocks the
approval later.

- The first document creates the plan's run in `preparing`. A plan has at most
  one live run, also when two attaches race (the second gets
  `409 release-run-conflict`).
- The same document again changes nothing (`"unchanged": true`).
- A changed document replaces the contents of a run no person has approved
  yet and withdraws its pending `release-control-approve` cards for other
  contents, so an approval of the old contents binds nothing. A plan card
  opened before the change pins the old digest: approving it approves the
  plan, not the new contents, which get their own card.
- Once a person's approval is bound to the run's contents, attaching is
  refused with `409 release-contents-approved`. To change approved contents, a
  person cancels the run (`lotan release run cancel`) and the document is
  attached again, which creates a new run.
- A released, cancelled or frozen plan is refused with `409 release-plan-state`;
  an unknown plan and another repository's plan both get
  `404 release-plan-not-found`.

Every outcome is audited as `release_run.attach`, and a failure answers
without database error text. The reply is
`{"run": <lotan.release.run/v1>, "created", "unchanged"}`.

## The run

A run is stored in `hub_release_runs` with its steps in `hub_release_steps`.
Its states are `preparing`, `merging`, `qualifying`, `awaiting_promotion`,
`releasing`, `rolling_out`, `soaking`, `updating_fleet`, `released`,
`rolling_back`, `retrying`, `needs_human` and `cancelled`. The schema also
stores `fixing`, which no transition enters: the hub does not drive a run
found in it and attaches no second run to its plan (`409
invalid-release-run-state`) until an admin cancels it.

| Step | `versioned-artifact` (`lotan`) | `staged-monorepo` (`zaphon`) | `continuous-gitops` (`tevel`) |
|---|---|---|---|
| Prepare planned PRs | yes | yes | yes |
| Merge planned PRs | yes | yes | yes |
| `main` CI green | yes | yes | yes |
| Qualification | RC sandbox, staging | dev instances | on the PR |
| Promote approval (solo plans) | yes | yes | yes |
| Release PR, tag, assets, image | yes | yes | no |
| Rollout | GitOps PR in the rollout repository | instance pin PR | CI apply and Flux |
| Operator steps | where `after` says | where `after` says | where `after` says |
| Soak | yes | yes | yes |
| Fleet | with `fleet = true` | no | no |

- **Restarts.** A step saves its intent before it acts and its result after.
  After a restart, a returned release or a resume, the controller looks up
  what an unfinished step did (a merged PR, a revert branch, a workflow run, a
  fleet target) and adopts it instead of acting again. Two servers never run
  one step: each takes the step's row lock with its instance id. A run is
  written only while its state and `updated_at` are the ones the writer read,
  so a soak action that lands meanwhile is never overwritten.
- **Cards survive restarts.** Every escalation a run raises is stored on the
  step that raised it, the one waiting on the answer (a missing
  combined-change review on the merge step that waits for it, not on the
  finished prepare step that records the review). On the first pass after a start the controller raises
  again, once, those of a run that is `needs_human`, rolling back or retrying
  (its fix step) and of every step still in flight or waiting. A wake no
  supervisor received lives only in the hub's memory, so a restart (a rollout
  of the hub itself causes one) would otherwise lose it; a repeat of a card
  the supervisor has is merged quietly. Only a card the run still stands
  behind after that pass is raised again (see the self-closing escalations
  below): a resumed run's needs-human card or an arrived review's is not
  reopened only to close as `cause_gone` on the next pass.
- **Cadence.** The controller runs a minute after the hub starts, then every
  minute, and at once after any release approval decision or operator step
  report.
- **Ownership.** While an admin owns the release, the step in flight finishes
  and no new step starts. The step merges, reverts, dispatches and publishes
  nothing more until the release is returned.
- **A person's no.** Directly before every merge, revert, operator dispatch
  and fleet target, the run reads the release owner, the `release_hold` of the
  released and the target repository and the plan again. While an admin owns
  the release, a person's hold stands, the plan is frozen or cancelled, or
  another open plan that is not frozen has an unresolved migration collision,
  the step waits with that reason. A rollback never waits on a migration
  collision, and a frozen plan never holds another plan's run: a plan the
  failed soak froze cannot deadlock the rollback. A waiting rollback also
  wakes the supervisor `release-needs-human`. A frozen or cancelled plan and
  a migration collision also take the plan's authority from every merge it
  covers, at the hub's merge gate too. The run reads itself again too: once
  a person cancelled or resumed it (or it moved to another attempt), the pass
  merges, reverts and dispatches nothing more and writes nothing to it, so a
  cancel stops the remaining planned merges of the pass at once. The release
  PR manager reads the holds, the plan and the owner again directly before it
  merges a release PR under a release plan.
- **Merges.** A planned PR merges in `patch-only` on the plan's authority
  once its checks are green, the acceptance gate passes at that head and any
  required combined-change review passed at that head. The train stays in
  `patch-only`, so an unplanned capability PR is still refused. A person's
  `release_hold` blocks everything.
- **Conflicts and reviews.** A conflicting planned PR gets one drained fix
  bead per try; after 2 failed tries the run asks a person. A merge needs a
  passing combined-change review when a sync had conflicts, both sides changed
  the same package, or either side changed a risk path.
- **Qualification and release PR.** Under release control, the hub reads
  `rc_qualify_workflow` (default `rc_qualify.yml` for `versioned-artifact`) at
  `main`'s tip (the `main` CI step's head) through its server forge instead of
  requiring a hub token in GitHub. It counts only a completed `push` or
  `workflow_dispatch` run on the default branch whose `rc_sandbox_layer1` and
  `rc_attest` jobs succeeded, records failed runs as failed, tracks `run_attempt`
  in the readiness document (treating a higher attempt of the same run ID after a
  failure as pending while queued/running and re-reading it on completion, while
  preserving a recorded pass across re-runs), and reads `database_rollback`
  (`proven`/`unproven`, default `unproven` only on `ErrArtifactNotFound` or an
  unparsable report; transient artifact read errors retry on the next pass) from
  the `rc-sandbox-report` artifact; it records the qualification with the plan id
  (adopting an existing non-waived row at that SHA) and never overwrites waived
  rows (`POST .../release-qualifications` remains for manual or other posting).
  A Release Please PR is accepted on its own `head_sha` qualification or on a
  passed qualification of its `base_sha` when that base is `main`'s tip and the
  PR changes only `.release-please-manifest.json` and the changelog resolved
  from `release-please-config.json` at the base commit; anything else fails
  closed. Superseding prior qualifications happens only against a qualified SHA.

## Rollout, soak and failure

- **Rollout.** For `lotan`, the hub adds the image tag to the companion
  rollout PR (or uses Flux's tag-only PR when nothing ships with the tag),
  merges it, and verifies that it runs the new version, is healthy and has not
  restarted, within 20 minutes. A rollout is a deploy: under a `deploy_hold`
  of the released or rollout repository it waits and merges nothing, and an
  operator job is not dispatched, until the hold is lifted. A rollout or
  rollback PR with failed checks (checks held for approval are not failed),
  or one that has not merged an hour (`ReleaseMergeWaitTimeout`) after the
  hub first waited on its head, stops the run for a person: a failed rollout
  step or a failed rollback, with a `release-needs-human` sev1. A new head
  starts the hour again, and so does any time the step waits on a person's
  hold, a freeze or an admin's ownership: held time never counts, so one
  passing GitHub error after a long hold is waited out. The hub also waits at
  most that hour for Flux's tag-only PR of the new version (held time again
  not counted); without it the rollout step fails and the run stops for a
  person with a card. When a verified tag-only Flux PR is ready (not draft, not
  conflicting, not checks-held, and its head branch lives in the rollout
  repository itself rather than a fork) and still has no checks after a 1-minute grace
  (`ReleaseFluxChecksGrace`), the hub pushes one empty commit to its branch via
  the Git Data API (no force) to start checks — at most once per PR, recorded on
  the step before pushing so restarts and resumes never push a second one —
  while the 1-hour `ReleaseMergeWaitTimeout` remains the fallback. A blanket deploy
  grant never deploys while `release_hold` is set, so it cannot deploy
  around the freeze a failed soak sets.
- **Operator steps** run only as the configured workflow, dispatched on the
  default branch with a one-time nonce. The job claims its step at
  `POST /api/v1/release-steps/{stepId}/claim` with a GitHub OIDC token
  (audience `lotan-hub`) and the nonce; hub tokens are refused there. The
  claim reads the holds again: a `deploy_hold`, a person's (or another run's)
  `release_hold` on the run's or the workflow's repository, the run's plan
  frozen or cancelled, or an open colliding plan that is not frozen refuses
  it with `409` (`release-train-blocked` for a hold, `release-plan-held` for
  a plan; audited `denied`, the step stays dispatched), and anything it
  cannot read refuses it with `503`. The hold
  the run's own failed soak set does not refuse its retry's claim. A step
  not claimed within 15 minutes fails; a failed operator step never retries.
- **Soak.** The hub compares fixed signals with a baseline taken before the
  rollout: health, restarts, WARN and ERROR rate, live workers and
  supervisors, drains, stuck work, alerts and configured probes. Missing data
  extends the soak and never passes it. Runs with `staged-monorepo` (`zaphon`)
  or `continuous-gitops` (`tevel`) archetypes require at least one configured
  URL or workflow probe under `[repos."<id>".release_control.probes."<name>"]`
  by default — enforced both at config load when the repository's archetype is
  configured and at run time from the plan's archetype — unless `require_probes
  = false` is set explicitly; missing, unreadable, in-progress, or empty probe
  results block rollout verification and soak completion (never a silent pass).
  Rollout and rollback deploy workflows are matched by head commit SHA alone
  (and adopted merges record the forge's `merged_at` timestamp when available)
  so merges or reverts discovered late still find their runs. Rollout
  verification reads all configured deploy workflows and probes before deciding
  so a hanging or missing workflow never hides a definite workflow or probe
  failure: a failed deploy workflow triggers diagnosis/rollback immediately, a
  definite probe failure past the 20-minute verification limit (measured from
  when verification begins) fails the step for diagnosis/rollback, and only
  when there is no definite failure does timing out on missing data (e.g. a
  hanging deploy workflow or a scheduled workflow probe that has not run yet)
  stop the run for a person (`needs_human`) without rolling back, naming all
  missing items; on the rollback path any verification timeout escalates to
  `needs_human`.
  URL probes refuse userinfo and query strings in config, do not follow
  redirects, and omit the URL from error details; workflow probes require a run
  created at or after the completion time of the last deploy workflow run
  (persisted on the rollout step so rollout verification and soak share the
  same cut-off, preventing pre-deploy probes on old code from counting), or at
  or after the rollout merge (on a `continuous-gitops` retry, the start of the
  retry's `main_ci` step) when no deploy workflow is configured; and configured
  probes require two consecutive failures during
  soak before failing the run (matching `/healthz`; for single-run workflow
  probes, a failing run remains failing across samples until superseded by a
  newer passing run). After any probe or `/healthz` failure, that signal must
  record at least two consecutive passing samples (matching its failure
  threshold) before end-of-soak can pass; until then the soak stays `soaking`
  instead of passing healthy. If a signal is still failing or recovering when
  the soak reaches twice its planned length (`MaxEndAt`), the soak escalates to
  `needs_human` rather than passing or extending forever.
  The supervisor may extend a soak (up to twice its planned length) or fail it,
  never shorten or pass it; under release control
  `POST .../release-promotions/{promoId}/soak-result` answers
  `403 release-control-soak` for `healthy` and `failed` alike: a soak fails
  through its run (`lotan release run soak fail`, or
  `POST .../release-runs/{runId}/soak` with `fail`).
- **Rollback.** A failure after rollout opens one revert PR of the rollout
  merge, so the tag and its settings go back together, sets `release_hold`
  with the run in `hold_run_id` and freezes the other plans. Rollback is not
  automatic when the database rollback is unproven, an operator step already
  ran in the attempt, or the revert conflicts: the run goes to `needs_human`.
  A rollback that failed (a red check on the revert, a merge that never
  landed) is not final: `lotan release run resume` without `--retry` puts the
  run back in `rolling_back` and starts the rollback again with the same
  revert PR, never the failed forward step before it.
  If the hub itself goes down after its rollout and cannot roll itself back,
  the supervisor watches its `SupervisorConnect` stream (with gRPC keepalive)
  against the locally cached release run state (`runtime-state.json`); after 10
  minutes of gRPC `Unavailable` errors or an unacknowledged silent stream while
  a known run is `rolling_out` or `soaking`, the supervisor raises a local
  `sev1` escalation
  (`hub-lost-during-rollout`, worded as unreachable from this host) once per
  outage with the rollout `git revert` command, sends it as a local wake to the
  supervisor, and resolves it automatically as soon as the hub answers
  (including with an error, proving reachability) or on reconnect once the
  stream stays healthy. Supervisors
  older than this change treat the `release-run-state` wake as an ordinary wake
  (an extra supervisor turn per state change), so the supervisor fleet should
  be on this version before release control is switched on (`lotan-cxpa7.15`).
  That freeze (`release-step-failed`) and every `release-needs-human` wake
  carry `at_risk: [release]` and `blocking`, so each is a sev1
  `needs_decision` escalation that counts as needs-you. Person-only
  `release-needs-human` wakes (`needsHuman`, `rollbackWaits`, operator step
  confirmation, and unapprovable release contents) also carry
  `suggested_action: owner-decision` and a recommendation; the retrying
  `diagnosis:<attempt>` wake does not, because the supervisor may resolve it
  itself. Each failure of the
  run, across attempts, carries the next `condition_rank`, so a later failure
  (a new attempt, or the same attempt after a person resumed it) reopens an
  answered escalation instead of staying quiet. These escalations close by
  themselves: every controller pass reports what each live run still stands
  behind (its `release-needs-human` escalations while it is `needs_human`;
  its freeze while it is `retrying` or `rolling_back`; its missing-diagnosis
  escalation while it retries with no fix PR, raised again once its last
  fix PR closes unmerged; a combined-change review that
  never arrived until a verdict for that head does; an operator step until a
  person confirms it), and the hub closes the rest as `cause_gone` before
  the pass's wakes go out. A released, cancelled or resumed run's sev1 thus
  closes on the next pass; a repository whose pass failed keeps its own.
- **A person's hold wins.** When a person's `release_hold` is active (the
  train was last written by anyone but the hub) as the soak fails, the run
  leaves the row unchanged: no `hold_run_id`, the person's name and reason
  stay, and the run goes to `needs_human`. The run never takes such a hold
  over, so no retry passes it and no release lifts it. The run reads and
  rewrites the train row under the server's per-repository release-state
  lock, so a `deploy_hold` set at the same moment is kept, and writes its
  hold and `hold_run_id` in one statement, so a crash never leaves the run's
  hold looking like a person's. The release train watcher takes the same lock
  and keeps the row's `updated_by` while a hold is set, so a new `.0` release
  never makes a person's hold look like the hub's.
- **Freezes are recorded first and undone before `released`.** The plans a
  failed soak freezes are stored on the attempt's fix step before any is
  frozen, so a crash in between loses none. A finishing run lifts its own
  hold and returns those plans (only a plan still frozen by this run) before
  it records `released`; when that fails, the run is not recorded released
  and the next pass tries again. A cancelled run keeps its freeze until a
  person runs `lotan release run unfreeze` (admin token; also for a released
  run whose thaw failed earlier). A run still in progress keeps its freeze
  for its retry and is refused. Any single frozen plan, a run's own plan a
  supervisor froze included, leaves its freeze through an admin's
  `POST /api/v1/repos/{repoId}/release-plans/{planId}/unfreeze`
  (`{"reason"?}`; human admins only, with a recent sign-in, audited as
  `release_plan.unfreeze`, `409` for a plan that is not frozen or without
  release control). The plan goes to the state the run that froze it
  recorded, else to `awaiting_plan_approval` when it has a migration
  collision (where rejecting its card cancels it), else to `needs_human`.
- **Cards stay with the run.** Deciding a run's `release-control-approve`
  card closes only that card's escalation, never the run's
  `release-needs-human` or freeze sev1 (their target is also the run id). A
  `needs_human` run with no stored card for its last failure (the hub stopped
  between recording the state and raising the card) gets one built from its
  stored failure on the next pass, once.
- **Retries.** A run has at most `max_attempts` attempts. The next one starts
  without a new approval only when everything merged since is the run's own fix
  PRs, and none changes a `gate_paths` file, adds a migration or follows a
  person's hold. Only those fixes and the run's release PR pass the hold the
  run's failed soak set; setting a hold by hand clears `hold_run_id`, except
  a holds call that sets only `deploy_hold`, which keeps the run's
  `release_hold`, `hold_run_id` and reason (the person is audited), so the
  rollback merges once `deploy_hold` is lifted. A fix PR counts as the run's
  only after its files were read and passed the change checks; one whose
  files cannot be read is not stored as a fix and the run waits. A released
  run lifts its hold and returns the plans it froze.

## An admin's way out

A person's no always wins, and an admin can always leave: a run in any
state that has not ended (`fixing` included) can be cancelled; a cancelled
or released run's freeze is undone with `lotan release run unfreeze`; any
plan still frozen leaves through the plan unfreeze route; a person's hold is
lifted through the holds route; ownership is returned with
`DELETE .../release-owner`. None of these is refused while another admin
owns the release (the reply and audit carry `release-owned-by:<owner>`).

## Fleet

The hub publishes a version target per host group after the server soak
passes. Hosts with `[update] follow = "hub"` drain, download and verify that
release themselves, write the plan's host settings after the new binary runs
(and remove them before a rollback below their `minVersion`), and restart the
supervisor last. An older version is accepted only as a rollback to one of the
host's own snapshots. The run is `released` when every live host is on the
target; offline hosts are listed as lagging.

## CLI and dashboard

```text
lotan release run status [--hub-repo R] [--run ID] [--json]
lotan release run attach --plan ID --control-file PATH|- [--hub-repo R] [--json]
lotan release run soak extend --minutes N --reason TEXT
lotan release run soak fail --reason TEXT
lotan release run review --pr N --head SHA --verdict pass|fail [--findings TEXT | --findings-file PATH]
lotan release run rerun-failed-jobs --workflow-run ID --reason TEXT  # supervisor (once per attempt) or admin
lotan release run resume [--retry] [--note TEXT | --reason TEXT]  # admin token; without --retry, supervisor may resume green main_ci/qualification with a reason
lotan release run cancel [--reason TEXT]             # admin token
lotan release run unfreeze [--reason TEXT]           # admin token; a cancelled or released run
# a single frozen plan: POST /api/v1/repos/{repoId}/release-plans/{planId}/unfreeze (admin, no CLI verb)
lotan release run confirm [--step ID] [--note TEXT]  # admin token
```

`status --json` (`lotan.release.run/v1`) holds what a new supervisor session
needs: the run, its attempt and step, open requests, soak signals and lagging
hosts. `lotan supervisor self-release run` refuses, without creating a tag,
when the hub controls the repository's releases, and names the hub's release
run instead. The routes are listed in
[`scheduler-web.md`](./scheduler-web.md); the Releases tab shows the run's
steps, attempt, soak signals and lagging hosts, and the plan card warns for
every Terraform root that any planned change will be applied, including
deletions.

## Proving the database rollback

The RC sandbox (`.config/mise/scripts/lotan-rc-sandbox.sh`) runs an advisory
`pg_downgrade` stage: the previous stable `lotan-server`, the RC, the previous
version again and the RC again start on one fresh Postgres database, each
writing rows, and every start must keep every row. Only a pass sets the
`lotan.release.sandbox/v1` report's `database_rollback` to `proven`; a failure
leaves it `unproven` and does not fail the RC.

```bash
LOTAN_RC_BIN=... LOTAN_RC_SERVER_BIN=... CI_REPO=tehomio/lotan \
  bash .config/mise/scripts/lotan-rc-sandbox.sh --stage pg_downgrade
```

## Test coverage

`IT-HUB-21` (`internal/itest/seam_hub_release_control_test.go`) drives one
release run on a real `lotan-server` from its control document to `released`,
without writing the run to the hub store: the startup refusals; the document
attached through `POST .../release-plans/{planId}/control` and with
`lotan release run attach`, the undeclared-coupling refusal and the contents
approval, then an attach refused after the approval (409) and by another
repository's supervisor (403), both audited; the planned merge in
`patch-only` while an unplanned capability PR stays refused; the supervisor's
review, soak and resume limits and the claim route refusing hub and forged
tokens; the release PR merged on the plan's authority (with `rc_qualify` ingestion and
the base-commit release PR gate) and the published release; the rollout
through Flux's tag-only PR in the GitOps repository (including the empty-commit
check trigger), with a restart in the middle that reports the new version and
repeats no step; a soak the supervisor fails, the rollback through a revert PR made from the
GitOps mirror and verified by a restart on the old version; the run's fix PR
merged through its hold and attempt 2 (a new qualification, release PR and
rollout); a healthy soak and the operator step after it, claimed exactly once
(a second claim is 409) with its result; `released` with the hold lifted;
`lotan release run status --json` and the refused local self-release. It
runs the test-only seam server (`internal/itest/seamserver`): the soak floor
passes on a clock the test steps forward, the controller runs every 50ms, each
restart reports the version the test chose and the operator job's OIDC token
is signed by a test key. The fake forge's release routes and the GitOps
repository are in `internal/itest/seam_hub_release_forge_test.go`.

`IT-HUB-24` and a leg of `IT-HUB-12` run their own release run on the same
world (`rcWorld`; they are in `internal/itest/seam_hub_release_legs_test.go`).

`IT-HUB-25` (`internal/itest/seam_hub_release_race_test.go`) drives the
`main_ci` race, bounded failed-jobs rerun, and supervisor resume journey on
`rcWorld`: a failed `main_ci` commit moves the run to `retrying`, refuses
supervisor resume while red (409), refuses `retry=true` and wrong-repo
supervisors (403), refuses a mismatched workflow run and accepts one
`rerun-failed-jobs` per attempt through `lotan release run rerun-failed-jobs`
(refusing a second with 409) before auto-advancing to `qualifying` on attempt 1
when the commit turns green; and on a `max_attempts = 1` run in `needs_human`,
refuses supervisor resume while red or under a person's `release_hold` and
resumes through `lotan release run resume --reason` once the hold is lifted and
the gate is green at the exact failed commit.
`IT-HUB-24`, the hub follow journey, runs a `[server] mode = "worker"` loop
with `[update] follow = "hub"`. It was a leg of `IT-HUB-03` until its two
worker updates and its hub restart took most of that scenario's budget on a
slow runner, so it has a budget of its own. The loop runs from a private copy
of the test-only lotan (`internal/itest/seamlotan`, built as release 0.20.0; the suite's
shared binaries are never swapped). Once the restarted hub verifies the
rollout, the controller publishes the early host group's fleet target. The
worker drains, downloads release v0.21.0 through the `gh` shim, checks its
`.sha256` sidecar, swaps its binary and restarts onto it. The hub refuses the
repository's asset PR (`lotan/update-assets-0.21.0`) with
`asset-workers-behind` while the worker runs 0.20.0, and merges it once the
worker reports 0.21.0. After the supervisor fails the soak and the rollback
PR merges, the rollback target takes the worker back to its own 0.20.0
snapshot and holds 0.21.0. The test-only lotan steps the hub follow every
50ms through `cli.WithFollowInterval`. A lotan built as the release builds it
has no such switch (`TestHarnessReleaseLotanHasNoSeamSwitch`). Under `-race`
the test-only lotan runs itself again with `GORACE=atexit_sleep_ms=0` when its
environment has none, because the updater runs its children (the assets
reconcile and the health probes) with an allowlisted environment that drops
`GORACE`, and each of them would otherwise sleep a second at exit.

The release control leg of `IT-HUB-12` runs under `release_pr_merge =
"human"`. A run's approved plan merges its minor Release Please PR with no
`release-pr-merge` card, and the merge audit names the plan as the authority.
The run of a breaking (solo) plan for 1.0.0 is staged and promoted by a
person, and its major release PR still opens the card and stays unmerged.

The leg cancels its minor run before the major one starts. Confirming an
operator step that has no workflow, and the admin unfreeze of a cancelled
run, stay covered by `internal/hubserver/release_runs_test.go` and
`internal/hubsupervisor/release_control_freeze_test.go`. `IT-LIVE-04` covers the
release run tables on Postgres and `IT-LIVE-05` the database rollback.
