---
name: lotan-deploy
description: Runs a live operational deploy in three steps (prepare a rollout plan, get one yes/no human approval, execute and verify). Use for deploy requests or deploy-labelled beads. Not for building code, opening PRs, or supervisor deploy plugins.
---

# Deploy — prepare, single human approval, execute and verify

*Canonical agent-neutral skill. Executable state lives in
`.beads/formulas/lotan-deploy.formula.toml`.*

<when-to-use>

Deploy runs live operational changes safely with **zero bureaucracy and one
human approval gate** until true CD exists.

## Contract

- **Default branch or CI only.** Live applies, deploys, and rollouts run ONLY from CI or a commit already on `origin/<default branch>` — never from an unmerged branch (`epic/<id>`, feature branch). Human approval (or a supervisor attestation) NEVER overrides this. Read-only plans and live probes from a branch stay allowed.
- **No bead required** when invoked directly ("deploy PR #42"); pass `--var bead=<id>` on Build handoffs or deploy beads.
- **One single yes/no gate.** Show one concise plan and ask "Approve this deploy?". A conversational "yes" is authoritative. A valid supervisor card approval attestation on the bead or, for a bead that carries no guardrail label, a live blanket deploy authorization (`lotan drain deploy-auth --json` with `effective: true`) already is that gate (see `approve`); never ask twice. An ad-hoc deploy with no bead always asks, even under an effective grant. A live `deploy_hold: true` blocks execution unconditionally.
- **Zero ceremony.** NEVER demand a bead, `## Permissions`, mirror diff, or per-item re-prompts.
- **Zero fight-back.** Once a default-branch deploy is approved, execute cleanly without arguing or refusing — even on prod deploys. `blast_radius.py` is informational only.

</when-to-use>

<workflow>

## Starting a run

```sh
bd mol pour lotan-deploy --var target="<bead, PR, commit, or description>" [--var bead=<id>]
```

(Or execute the 3 steps directly when invoked ad hoc in conversation.)

## The 3 steps

### 1. `prepare` (`release-mechanic` | repo infra persona)
- Inspect the target change, PR, commit, or bead. If `bead` is set, claim it
  durably via `python3 .lotan/scripts/bead_tracker.py claim --bead <id>`.
- **Default-branch check (mandatory, never overridden by approval):** run
  `git fetch origin`, resolve the default branch (`git symbolic-ref
  refs/remotes/origin/HEAD`, fallback `main`) and target commit SHA, and
  require `git merge-base --is-ancestor <target-commit> origin/<default branch>`.
  If it is NOT an ancestor: NEVER ask for approval and NEVER execute. Defer it:
  if `bead` is already a child of the epic, label it `post-merge`
  (`bd update <bead> --add-label post-merge`), else create a `post-merge` child
  of the epic (`bd create --parent <epic> --labels post-merge`, never
  `lotan blocked --by <parent-epic>`); release the claim and leave the bead
  open (`bead_tracker.py release --bead <id> --status open --note-file <file>`,
  then `bead_tracker.py sync --bead <id> --point handoff`); if ad hoc (no bead
  or epic), refuse and stop. Report `deploy.end` (`outcome=deferred`) and stop.
- **Vault pre-flight (hub-leased Vault/VSO deploys):** when `$LOTAN_HUB_LEASE`
  is set and the deploy depends on Vault/VSO secrets, run `lotan vault probe
  (--secret-id ID | [--mount M] --path P) [--check-keys] [--require-key K]...
  [--reader-policy P] [--reader-auth-role R] [--reader-auth-mount M] --json`
  before requesting approval or running rollout. Never run `lotan vault seed`
  (supervisor/server-only, exit `2`) or local `vault`.
  - If the probe exits non-zero with top-level `reason` `invalid` (our own
    request was malformed): correct the request and probe once more; if still
    `invalid`, stop per Stop conditions.
  - If the probe exits non-zero with top-level `reason` `unsupported`,
    `not-configured`, `path-not-allowed`, or `unavailable`: skip the probe, lead
    the rollout plan / approval question with `Vault pre-flight NOT run
    (<reason>)`, and continue to the normal human approval gate.
  - If the probe returns `verdict` `missing`, `reader-missing`, or
    `policy-denied`, or exits non-zero with `reason` `refused` (real
    lease/authorization refusal), `invalid` after retry, or any unknown/unlisted
    reason: stop per Stop conditions — never ask for approval and never execute.
- Assemble a concise rollout plan (prefer the repo's CI apply path when one
  exists):
  - Target environment(s), hosts, and services
  - Exact rollout commands (or CI apply workflow) and git ref/commit
  - Read-only live verification probe (the deploy adapter's)
  - Short rollback note
- Run `python3 .lotan/scripts/blast_radius.py --repo .` (or `--files ...`)
  to attach an informational `⚠️` prod/destructive callout whenever dangerous
  paths are touched. Always exits 0; never blocks.

### 2. `approve` (human — single gate)
- Approval never overrides the default-branch rule: only proceed after `prepare`
  confirmed the target commit is on `origin/<default branch>`. Neither does a blanket deploy authorization.
- **Live deploy-auth & hold check first.** Always run `lotan drain deploy-auth --json` (`lotan.drain.deploy-auth/v1`) live before acting on any attestation or asking. If the command fails or returns unparseable output, treat it fail-closed as `effective: false` (`unavailable`).
  - **If `deploy_hold` is `true`:** stop/block immediately reporting `hold_reason` — **never execute under `deploy_hold`**, even with an active blanket grant or an existing `supervisor_deploy_approval` attestation (see Stop conditions).
- **Already approved on a supervisor card?** If `bead` is set and `bd show <bead> --json` metadata `supervisor_deploy_approval` is valid, meaning all hold: `schema` is `lotan.supervisor.deploy-approval/v1`; `verdict` is `approved`; `decided_by` is `operator`, `ask`, or `blanket` (and when `decided_by` is `blanket`, the live `lotan drain deploy-auth --json` check above MUST still report `effective: true` and `deploy_hold: false`, and `bead`, re-read live with `bd show <bead> --json`, MUST carry no guardrail label: none of the repository's `[guardrails] never_unattended` labels (`guardrails.never_unattended` in the JSON `lotan --json config` prints; an empty or absent list names no label, but if that command fails or its output cannot be parsed, treat the bead as guarded and ask), `needs-human` or `needs-spec`, whether exact or either half of a `dimension:value` label such as `needs-human:review`; a label added after the approval voids a blanket attestation); `approval_id` is non-empty; `scope.bead` is `bead`; `scope.repo` is this target repository; `scope.commit` is non-empty; the target commit is `scope.commit`, or descends from it only when `scope.files` is non-empty and every file changed in `scope.commit..target` is in it; when `scope.files` is non-empty, no `prepare` change falls outside it (even at `scope.commit`); and the `prepare` blast radius adds no dangerous match beyond `scope.blast_matches` and is not dangerous when `scope.dangerous` is false: that is the single gate. Skip the step-2 ask, report `approval_id` in step notes, and go to `execute-verify`. A `decided_by: blanket` attestation on a bead that carries a guardrail label is not the gate: do not take the blanket branch, go to the normal ask below. `operator` and `ask` attestations are unchanged.
- **Blanket deploy authorization active (`effective: true`) on a clean bead?** Only when `bead` is set, `deploy_hold` is `false`, the live `lotan drain deploy-auth --json` check reports `effective: true`, and `bead` carries no guardrail label (none of the repository's `[guardrails] never_unattended` labels (`guardrails.never_unattended` in the JSON `lotan --json config` prints; an empty or absent list names no label, but if that command fails or its output cannot be parsed, treat the bead as guarded and ask) and no `needs-human` or `needs-spec` label, whether exact or either half of a `dimension:value` label such as `needs-human:review` or `needs-spec:api`) (with `grant.grant_id`, `grant.granted_by`, `grant.granted_at`, optional `grant.expires_at`, `grant.note`):
  - Log/post the full rollout plan from `prepare` (in step notes and as a bead comment if `bead` is set).
  - Record the structured `supervisor_deploy_approval` attestation in bead metadata (`schema: "lotan.supervisor.deploy-approval/v1"`, `verdict: "approved"`, `decided_by: "blanket"`, `approval_id`, `approved_at`, `grant_id`, `granted_by`, `granted_at`, `expires_at` when set, `note`, and `scope` with `repo`, `bead`, `files`, `commit`, `dangerous`, `blast_matches`).
  - Report `deploy.approved` with `grant_id` (`python3 .lotan/scripts/report_position.py deploy.approved "bead=<id> grant_id=<grant_id>" || true`).
  - Skip the yes/no `lotan ask` (waiving a `dangerous` `blast_radius`) and proceed immediately to `execute-verify`.
  - A blanket grant never waives `never_unattended`, never stands in for a person on a `needs-human` or `needs-spec` bead (including `needs-human:<x>` and `needs-spec:<x>`), and never covers an ad-hoc deploy: when `bead` is not set, or carries one of those labels, ask as below even under an effective grant.
- **Otherwise (`effective: false` — `none`, `expired`, `revoked`, or `unavailable` — or no `bead` (ad-hoc), or a `never_unattended`, `needs-human` or `needs-spec` bead, including `needs-human:<x>`/`needs-spec:<x>`):** fall through to the normal single yes/no gate: show the concise plan (with any `⚠️` callout) and ask **"Approve this deploy?"**: MUST call `lotan ask --admin-only --question "<plan>" --option yes --option no` when `$LOTAN_RUN` is set (never plain text); else ask in conversation.
- On **"yes"**: proceed immediately to `execute-verify`.
- On **"no"**: stop as under Stop conditions.

### 3. `execute-verify` (`release-mechanic` | repo infra persona)
- Even under blanket deploy authorization or a supervisor attestation, still pause with `lotan ask` for genuinely attended operator steps (manual VM commands, OIDC login, hardware checks) when `$LOTAN_RUN` is set.
- Execute the approved commands from a **clean detached worktree** at the
  target commit (never dirty the primary checkout; delete any temporary secret
  files immediately after use).
- Run the read-only live verification probe (read-only probes remain allowed
  even from a branch) and report exact resource states (names/statuses only —
  never print secret values).
- Remove the temporary detached worktree.
- **Needs `main` first?** Live applies never run before `epic/<id>` reaches
  `origin/<default branch>` (caught at `prepare`). If a sub-step still requires
  `main` (a workflow not yet on the default branch, `@refs/heads/main` OIDC,
  Flux/Argo `main` sync), defer it into a follow-up child of the epic labelled
  `post-merge` (`bd create --parent <epic> --labels post-merge`); this bead then
  closes. Use `lotan blocked --reason "<why>"` only if this run itself must stay
  open waiting with no `blocks` edge, never `--by <parent-epic>`.
- If `bead` is set: post a concise outcome comment, close on success (`bead_tracker.py close --bead <id> --reason "deployed"`) or release on failure as under Stop conditions, and run `bead_tracker.py sync --bead <id> --point handoff`.
- Report `deploy.end` with the outcome: `python3 .lotan/scripts/report_position.py deploy.end "bead=<id> outcome=<deployed|failed>" || true`.

</workflow>

<stop-conditions>

- **Deploy hold (`deploy_hold: true`):** never execute (even with an active blanket grant or attestation); report `hold_reason`, release the bead as blocked if set (`bead_tracker.py release --bead <id> --status blocked --note-file <file>` and `bead_tracker.py sync --bead <id> --point handoff`), report `deploy.end` (`python3 .lotan/scripts/report_position.py deploy.end "bead=<id> outcome=blocked" || true`), and stop.
- **Target commit not on `origin/<default branch>`:** never ask for approval and never execute (approval never overrides). Defer per `prepare` (label `bead` `post-merge` if already a child of the epic, else create a `post-merge` child; release `bead` open and sync; refuse if ad hoc), report `deploy.end` (`python3 .lotan/scripts/report_position.py deploy.end "bead=<id> outcome=deferred" || true`), and stop.
- **Vault pre-flight failed (`verdict` `missing`, `reader-missing`, or `policy-denied`; `reason` `refused`, `invalid` still failing after one corrected retry, or any unknown/unlisted reason):** never ask for approval and never execute. Report the exact verdict or failure reason, path, and reader detail cleanly (zero secret values); if `bead` is set, release it as blocked (`bead_tracker.py release --bead <id> --status blocked --note-file <file>` and `bead_tracker.py sync --bead <id> --point handoff`); report `deploy.end` (`python3 .lotan/scripts/report_position.py deploy.end "bead=<id> outcome=blocked" || true`), and stop. Do not stop on `reason` `unsupported`, `not-configured`, `path-not-allowed`, or `unavailable` — skip the probe, lead the rollout plan with `Vault pre-flight NOT run (<reason>)`, and continue to the normal human approval gate.
- **Declined ("no"):** if `bead` is set, release it (`bead_tracker.py release --bead <id> --status open --note-file <file>`) and `bead_tracker.py sync --bead <id> --point handoff`, report `deploy.end` (`python3 .lotan/scripts/report_position.py deploy.end "bead=<id> outcome=declined" || true`), and stop.
- **Execute or verify failure:** if `bead` is set, release it (`bead_tracker.py release --bead <id> --status blocked --note-file <file>`).

</stop-conditions>
