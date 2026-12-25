---
name: lotan-research
description: Turns needs-spec work into a published OpenSpec and dependency-ordered beads through discovery, grill-me questions and a tiered architect pass. Not for implementing code, no-spec or mundane infra beads, or deploys.
---

# Research — discovery → grill-me → tiered OpenSpec → publish

*Executable state lives in
`.beads/formulas/lotan-research.formula.toml`.*

Research defines product choices, behavioral contracts, compatibility/security
posture, and observable acceptance, then publishes a concise OpenSpec and
creates dependency-ordered beads for Build. It never implements code.

<when-to-use>

Run Research ONLY for `needs-spec` work:
- **Product / backend:** new service, schema/proto/public API, or
  cross-domain behavioral change.
- **Infra realm:** adding, retiring, or replacing a service, host, IaC stack,
  or CI release flow (spec delta under `specs/infra/<service>/spec.md`, or a
  top-level flow capability). Mundane infra work (version bumps, moves,
  scaling, DNS/VLAN edits, secret rotation, bug fixes) is `no-spec` — send
  straight to Build.
- **Lotan realm:** capability-level change to a registered public surface in
  `openspec/specs/lotan/README.md`. Internal fixes and refactors are
  `no-spec`.

If discovery finds a `needs-spec` bead is `no-spec`, tell the requester at
`clarify` to switch the label and abandon.

</when-to-use>

<workflow>

## Starting a run

```sh
lotan worktrees setup \
  --repo . --worktree .worktrees/<goal-bead>/research-<change> \
  --branch research/<change>

bd mol pour lotan-research --var summary="<request>" --var change=<change> \
  --var research_worktree=<abs-path> [--var goal_bead=<id>] \
  [--var domain=<domain>] [--var mode=initial|amendment] \
  [--var architect_tier=architect|principal-architect]
```

Do all OpenSpec work in `<research_worktree>`, not the primary checkout.

## Tiered architecture rule

- **Default: `architect` (`capable/high`)** for standard research,
  single-domain changes, and amendments. NEVER burn `frontier/max` on simple
  research or zero-task amendments.
- **Opt-in escalation: `principal-architect` (`frontier/max`)** ONLY when a
  high-complexity trigger applies (new service/crate/IaC stack, cross-domain
  architecture, DB/proto public schema, auth/secret design) or the requester
  explicitly requests it.

## Step flow

1. **`claim` (`workflow-mechanic`)** — worktree off `origin/main`, claim
   `goal_bead`, then resolve handoff (`planning-pr`|`branch`|`local-copy`) and
   gate from `lotan --json status | jq .lifecycle`, narrowed by
   `handoff:<token>`/`gate:<token>` labels within `allowed`; record both.
2. **`understand` (`architect`)** — one targeted read-only pass over code,
   `docs/`, `openspec/`, and tracker history. For `infra/` or rollout work,
   run the repo's read-only live probe and record exact command + output as
   `## Live evidence`. Look facts up rather than asking.
3. **`clarify` (human — `grill-me`)** — walk the decision frontier in batched
   rounds: MUST use `lotan ask` when `$LOTAN_RUN` is set (never
   plain text), else structured questions, recommended option first. Re-evaluate
   downstream nodes after each round, confirm scope, and record
   `## Settled decisions` verbatim.
4. **`design` (`architect` | `principal-architect`)** — write concise OpenSpec
   artifacts in `openspec/changes/<change>/`:
   - `proposal.md` — problem, scope, `## Settled decisions`, `## Live evidence`
   - `design.md` — architecture, interfaces, failure modes, testing approach
     per [`docs/testing.md`](../../docs/testing.md), and an `## IT Impact`
     section listing integration scenarios to `add`, `update`, `retire`, or
     `none (<reason>)` (see its integration testing policy), plus `[spec_tests]`
     binding plans (`@spec-ref:` / `SpecRefs` / justified waivers) whenever
     lifecycle `[spec_tests] enabled` is true
   - `tasks.md` — dependency-ordered tasks, owners from lifecycle
     `package_owners` (`paths` prefix match, else lowest capable engineer
     tier), and file hints (plus optional lean `plan.yaml`). Mark every task
     that changes a live system (any IaC/Terraform apply, deploy, rollout, or
     live state mutation) `post-merge` — deploys run only from CI or
     `origin/<default branch>`, never a branch; keep code, config, and
     read-only plan/probe output in normal (pre-merge) tasks. A task that
     only tidies up after the merge and that nothing else waits on (a Miro
     or diagram sync, a follow-up docs chore) is `post-merge-chore`, never
     plain `post-merge`: it does not hold the epic open.
   - `specs/.../spec.md` — behavioral spec deltas when applicable (keep IPs,
     ports, sizing, and secret paths in `docs/`, not specs).
5. **`plan-review` (`plan-architect`)** — 1 cold review against the real git
   tree. Block ONLY on broken design, codebase contradictions, or unbuildable
   dependencies; treat `## Settled decisions` as closed. Fix critical issues
   in-place. Minor edits NEVER trigger a second round.
6. **`approval` (human)** — approve the concise plan and settled decisions.
   Apply small tweaks in-place without re-review. Under `handoff=planning-pr`
   the default is auto-drain: the accepted epic joins the active drain list on
   publish. The requester may opt out per run ("approve & publish without
   draining"). The step records `drain=yes` or `drain=no`.
7. **`publish` (`release-mechanic`)** — by handoff: `planning-pr` pushes
   `research/<change>`, opens the planning PR, then squash-merges it, strictly
   in that order (pin = merge SHA); run each of those commands in its own
   sequential call and wait for it to finish, never as parallel tool calls
   (the merge needs the PR the previous call opened); `branch`
   pushes, no PR (pin = head); `local-copy` no push (pin = local commit).
   Create or update the epic (pin in notes) and child beads labelled
   `persona:<package_owners persona>` plus `post-merge` on **every child that
   changes a live system** (any IaC/Terraform apply, deploy, rollout, or live
   state mutation — nothing is applied to a live system from a branch) as well
   as any child needing `epic/<id>` merged to `main` first (new default-branch
   CI workflows, `@refs/heads/main` OIDC, Flux/Argo `main` sync, `main`-built
   artifact consumers); keep code, config, and read-only plan/probe output in
   normal (pre-merge) children. Label a non-blocking follow-up child
   `post-merge-chore` instead (Miro or diagram sync, follow-up docs chores,
   anything neither the epic's outcome nor a downstream epic depends on): it
   runs against `main` once the epic merges, the hub detaches it as a
   `discovered-from` bead and closes the epic once its integration lands, so
   downstream epics unblock. A child that needs `main` and must finish before the epic is
   done stays blocking `post-merge`; a live-system change is never a chore;
   a bead carrying both labels is blocking. Live-rollout tasks need gate
   `merged-pr`, `planning-pr`, and `deploy_adapter.value`, else stop. Hand off
   `goal_bead` (`release --status open` for `initial`; `close` for
   `amendment`), `bead_tracker.py sync`, and `lotan worktrees cleanup`.
   When `drain=yes` and `$LOTAN_RUN` is unset, enrol the epic with
   `lotan drain add --if-absent <epic> --note "research:<change>"` (best-effort;
   a failure warns with the manual command). A scheduler-dispatched run does not
   call `drain add`: the host scheduler enrols the epic from the `research.end`
   signal. Report `research.end` with `outcome=published epic=<epic> change=<change>
   drain=<yes|no>`; an abandon reports `outcome=abandoned`.

</workflow>

<stop-conditions>

At `clarify` or `approval`, if the requester abandons: release `goal_bead` to
`open` with a concise note (`bead_tracker.py release`), run
`bead_tracker.py sync`, clean up via `lotan worktrees cleanup`, and report
`research.end` with `outcome=abandoned`. An abandoned run never adds a drain.

</stop-conditions>
