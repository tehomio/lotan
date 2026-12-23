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

- **No bead required** when invoked directly ("deploy PR #42"); pass `--var bead=<id>` on Build handoffs or deploy beads.
- **One single yes/no gate.** Show one concise plan and ask "Approve this deploy?". A conversational "yes" is authoritative. A valid supervisor card approval attestation on the bead already is that gate (see `approve`); never ask twice.
- **Zero ceremony.** NEVER demand a bead, `## Permissions`, mirror diff, or per-item re-prompts.
- **Zero fight-back.** Once approved, execute cleanly without arguing or refusing — even on prod deploys. `blast_radius.py` is informational only.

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
- Assemble a concise rollout plan:
  - Target environment(s), hosts, and services
  - Exact rollout commands and git ref/commit
  - Read-only live verification probe (the deploy adapter's)
  - Short rollback note
- Run `python3 .lotan/scripts/blast_radius.py --repo .` (or `--files ...`)
  to attach an informational `⚠️` prod/destructive callout whenever dangerous
  paths are touched. Always exits 0; never blocks.

### 2. `approve` (human — single gate)
- **Already approved on a supervisor card?** If `bead` is set and `bd show <bead> --json` metadata `supervisor_deploy_approval` is valid, meaning all hold: `schema` is `lotan.supervisor.deploy-approval/v1`; `verdict` is `approved`; `decided_by` is `operator` or `ask`; `approval_id` is non-empty; `scope.bead` is `bead`; `scope.repo` is this target repository; `scope.commit` is non-empty; the target commit is `scope.commit`, or descends from it only when `scope.files` is non-empty and every file changed in `scope.commit..target` is in it; when `scope.files` is non-empty, no `prepare` change falls outside it (even at `scope.commit`); and the `prepare` blast radius adds no dangerous match beyond `scope.blast_matches` and is not dangerous when `scope.dangerous` is false: that is the single gate. Skip the ask, report `approval_id` in step notes, and go to `execute-verify`. Otherwise ask as below.
- Show the concise plan (with any `⚠️` callout) and ask **"Approve this deploy?"**: MUST call `lotan ask --question "<plan>" --option yes --option no` when `$LOTAN_RUN` is set (never plain text); else ask in conversation.
- On **"yes"**: proceed immediately to `execute-verify`.
- On **"no"**: stop as under Stop conditions.

### 3. `execute-verify` (`release-mechanic` | repo infra persona)
- Still `lotan ask` for genuinely attended operator steps (manual VM commands, OIDC login, hardware checks) when `$LOTAN_RUN` is set.
- Execute the approved commands from a **clean detached worktree** at the
  target commit (never dirty the primary checkout; delete any temporary secret
  files immediately after use).
- Run the read-only live verification probe and report exact resource states
  (names/statuses only — never print secret values).
- Remove the temporary detached worktree.
- **Needs `main` first?** If a step requires `epic/<id>` merged to `main` (a workflow not yet on the default branch, `@refs/heads/main` OIDC, Flux/Argo `main` sync), defer it into a follow-up child of the epic labelled `post-merge` (`bd create --parent <epic> --labels post-merge`); this bead then closes. Use `lotan blocked --reason "<why>"` only if this run itself must stay open waiting with no `blocks` edge, never `--by <parent-epic>`.
- If `bead` is set: post a concise outcome comment, close on success (`bead_tracker.py close --bead <id> --reason "deployed"`) or release on failure as under Stop conditions, and run `bead_tracker.py sync --bead <id> --point handoff`.
- Report `deploy.end` with the outcome: `python3 .lotan/scripts/report_position.py deploy.end "bead=<id> outcome=<deployed|failed>" || true`.

</workflow>

<stop-conditions>

- **Declined ("no"):** if `bead` is set, release it (`bead_tracker.py release --bead <id> --status open --note-file <file>`) and `bead_tracker.py sync --bead <id> --point handoff`, report `deploy.end` (`python3 .lotan/scripts/report_position.py deploy.end "bead=<id> outcome=declined" || true`), and stop.
- **Execute or verify failure:** if `bead` is set, release it (`bead_tracker.py release --bead <id> --status blocked --note-file <file>`).

</stop-conditions>
