# Proposal: Supervisor Release Control (`supervisor-release-control`)

Phase 2 of giving release control to the supervisor. Phase 1 is `supervisor-identity-and-release-ownership`.

## Problem

Releasing `lotan`, `tevel` and `zaphon` takes a hand-run session that plans, prepares PRs, merges them, runs the release, rolls it out, updates the fleet, watches a soak and handles failures (`.pi/release-plan.md`, `.pi/release-tools/`). `lotan-xc5p6` (`agentic-release-pipeline`) already covers part of this. The rest has no owner:

| Hand-run step | Covered by | Gap this change fills |
|---|---|---|
| Plan: order, batching, risk, migration numbers | `lotan-xc5p6` | what must ship together; which operator steps a release needs |
| Prepare a feature PR | closeout, but it leaves held PRs alone | conflicts on a planned PR; a review of the merged result |
| Merge it | admin `override` by hand | an approved plan authorizes its own merges |
| Qualify, promote, freeze | `lotan-xc5p6` | a retry of the failed release |
| Release PR, tag, assets | `ReleasePRManager` | plan approval instead of a second card; asset and image check |
| Roll out | by hand | tag and settings in one PR; verification; rollback of both |
| Operator-only steps | by hand | locked CI jobs |
| Update the fleet | by hand | hosts follow a hub-approved version |
| Watch the soak | `lotan-xc5p6` records a result | the measurements behind the result |
| Survive a restart | nothing | run state on the hub |

## Live evidence

From the 0.16.0 release on 2026-12-22:

- `main` CI failed twice because the integration suite outgrew its 90s limit. The fix raised a limit (`#579`), so it needed Aaron.
- Flux's tag-only PR (`tevel` `#3597`) would have turned the acceptance gate on for two repositories. The tag and the settings had to ship together (`#3598`).
- Local gate files with mode `0644` were refused until they were `0600`. 0.15.1 refused the new `[acceptance]` table, so `lotan` had to be paused until its worker was updated.
- Merging `main` into `#510` opened a security hole that neither side had alone.
- Acceptance runs never finished on 0.16.0 (`lotan-m9m0c`). No fixed check would have caught that.
- Production has no deploy adapter configured, and the server image has no `kubectl`. Rollout is a GitOps PR in `tevel`.
- `~/.lotan/supervisor/runtime-state.json` had `session_generation` 109: supervisor sessions are replaced often, so a release cannot live in one.

## Scope

### In scope
- A persisted release run with ordered steps, for all three repository types of `lotan-xc5p6`.
- Plan contents: PRs, companion PRs, operator steps, host settings and soak length, all covered by one approval.
- Conflict beads and a combined-change review for planned PRs.
- Rollout and rollback as GitOps PRs, and a check that the running service matches.
- Locked CI jobs for operator steps, authorized per step by the hub.
- Hosts that follow a hub-approved version, with their settings.
- Soak measurement against a baseline.
- Up to 3 attempts per release.
- Companion work in `tevel` and `zaphon`.

### Out of scope
- `lotan-xc5p6`'s risk scoring, qualification and golden suite. This change calls them and changes three of its rules (see below).
- `lotan-q1xvd`'s blanket deploy authorization. It stays a separate grant; a release run neither needs nor creates one.
- Reverting commits on `lotan`'s `main`. Only GitOps repositories are reverted.
- Hosts without a hub connection.

## Settled decisions

Answered by Aaron on 2026-12-22 (chosen option first; free text quoted).

1. **Identity:** "Own token, no refusal". The supervisor gets its own named, repo-scoped supervisor token; people and sessions get named admin tokens, so the audit log shows who acted. An admin token still works for the supervisor, with a warning.
2. **Admin token and release control:** "No, a warning is enough". Release control does not require the supervisor's own token. Aaron was told that a supervisor on an admin token could approve its own plan, including destructive steps, and accepted that.
3. **Approval:** "Keep tiers, plan covers the rest". `lotan-xc5p6`'s tiers stay (patch: automatic; batchable: plan approval; solo: plan and promote approval). An approved plan also lets the hub merge the PRs it names once green (no separate override), merge the release PR and roll out. Anything outside the plan asks.
4. **Sequencing:** "Two phases". Phase 1 does not depend on `lotan-xc5p6` and can ship early. Phase 2 builds on it.
5. **Repos:** "All three from the start": `lotan`, `tevel` and `zaphon`.
6. **Ownership:** "One owner, recorded on the hub". The supervisor owns by default; an admin can take over with one command. While someone else owns the release the hub refuses the supervisor's release actions and it only reports. Admin actions by a non-owner work, but warn and are logged.
7. **Conflicts:** "A worker, via a fix bead". After plan approval the hub files one fix bead on the epic branch. All gates rerun on the new commit, plus a review of what the two sides do together. After 2 failed tries it asks Aaron.
8. **Failures:** "Option 1 -- roll back, file fixes, attempt again. At most 3 runs (including original) can run before stopping to escalate to a human." Option 1 was: a failed soak rolls back automatically, including settings that shipped with the version, and freezes later releases; clear bugs get a fix bead; it always asks before changing a gate or limit, waiving a check, releasing something unplanned or resuming after a freeze. Retrying the same release within the 3 attempts is the one resume that does not ask.
9. **Retries:** "Approval carries over for fixes only". A retry proceeds without a new promote approval only if it adds nothing but the fix beads' PRs and passes every gate again. A migration, a destructive step or anything else outside the plan asks. Other releases stay frozen until this one succeeds or Aaron steps in.
10. **Operator steps:** "Yes, all of them". An approved plan covers the prod/moloch deploys, destructive Terraform plans and operator-only Terraform roots it names.
11. **Credentials:** "Only in locked CI jobs". The hub starts dedicated GitHub workflows on `main`, one narrow Vault role each. A job runs only after checking with the hub that an approved plan covers that exact step. Neither the hub nor the supervisor holds the credential. Aaron applies `vault/prod` once to create the roles.
12. **Destructive changes:** "Named roots, any changes". Approval names the roots; the job applies whatever Terraform plans in them. Aaron was told an unexpected deletion would go through.
13. **Fleet update:** "Hosts follow a hub-approved version": binary, user assets and the local settings named in the plan. Busy workers finish first; the supervisor restarts last. A repo's asset PR merges only once that repo's worker runs the new version. A rollback moves hosts back the same way.
14. **Soak:** "Hub measures, supervisor can only be stricter". Fixed signals against the level before the release. The supervisor may extend or fail a soak, never shorten or pass it. Defaults: 60 minutes, 2 hours for high-risk releases.
15. **Scope summary confirmed**, including: the hub runs every fixed step; models only propose plans, diagnose, resolve conflicts (workers) and review merged results.
16. **Order and other repositories:** Phase 1 ships as its own release between 0.17.0 and `lotan-xc5p6`, because `lotan-xc5p6` relies on the hub refusing the supervisor. The `tevel` and `zaphon` companion epics are filed at publish, blocked by the `lotan` release they need. Neither plan is added to the drain list at publish.

## Changes to `lotan-xc5p6`

Three of its rules change because of decisions 3, 8, 9 and 14. The spec deltas modify them.

1. **RC cycle cap:** it stops after 2 failed qualification cycles. Here one counter covers qualification, `main` CI, rollout and soak, and allows 3 attempts.
2. **Freeze:** a failed soak freezes every plan and sets `release_hold`, which blocks all merges. Here the failed plan may retry through that hold; everything else stays frozen.
3. **Soak result:** a supervisor token may post `healthy`. Here only the hub's measurement can pass a soak.

It also opens the `accepting-capabilities` window on plan approval. With release control on, the window stays closed, and only the PRs named in the plan can merge.

## Accepted risks

- **Self-approval:** a supervisor on an admin token can approve its own plan (decision 2). Phase 1's token switch closes this in practice; nothing enforces it.
- **Unexpected deletions:** an approved Terraform root is applied whatever the plan shows (decision 12). The job reports the affected addresses before it applies, but does not wait.
- **`vault/prod`:** the job for this root can change Vault roles, including its own. A plan that names it is as powerful as an operator login.
- **Workflow dispatch:** the hub's GitHub App gains `actions: write`, so a compromised hub could start any dispatchable workflow, including `infra_deploy_safe.yml` with `apply_destructive`.

## Blast radius and rollback

- Off by default: `[repos."<id>".release_control] enabled = true` in the trusted `--supervisor-config`.
- One additive migration with the next free number at build time (v13 in the current queue: v11 is reserved for lotan-rmmq and v12 is `drain-deploy-authorization`'s `hub_deploy_auth`).
- Additive proto fields. Older clients ignore the version target; `lotan` lists them as lagging.
- To turn it off, set `enabled = false`. A running release stops at its next step boundary and stays visible, and the hand-run procedure works again.

## Affected public surfaces

`lotan/supervisor-server-actions`, `lotan/cli`, `lotan/configuration`, `lotan/web`, `lotan/worker`. Companion changes in `tevel` and `zaphon` are listed in `design.md` §11.
