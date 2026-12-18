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
- **One single yes/no gate.** Show one concise plan and ask "Approve this deploy?". A conversational "yes" is authoritative.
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
- Show the concise plan (with any `⚠️` callout) and ask **"Approve this deploy?"**: MUST call `lotan ask --question "<plan>" --option yes --option no` when `$LOTAN_RUN` is set (never plain text); else ask in conversation.
- On **"yes"**: proceed immediately to `execute-verify`.
- On **"no"**: stop as under Stop conditions.

### 3. `execute-verify` (`release-mechanic` | repo infra persona)
- Execute the approved commands from a **clean detached worktree** at the
  target commit (never dirty the primary checkout; delete any temporary secret
  files immediately after use).
- Run the read-only live verification probe and report exact resource states
  (names/statuses only — never print secret values).
- Remove the temporary detached worktree.
- If `bead` is set: post a concise outcome comment, close on success (`bead_tracker.py close --bead <id> --reason "deployed"`) or release on failure as under Stop conditions, and run `bead_tracker.py sync --bead <id> --point handoff`. Report `deploy.end`.

</workflow>

<stop-conditions>

- **Declined ("no"):** if `bead` is set, release it (`bead_tracker.py release --bead <id> --status open --note-file <file>`) and `bead_tracker.py sync --bead <id> --point handoff`, report `deploy.end outcome=declined`, and stop.
- **Execute or verify failure:** if `bead` is set, release it (`bead_tracker.py release --bead <id> --status blocked --note-file <file>`).

</stop-conditions>
