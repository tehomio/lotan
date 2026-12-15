# Scheduler: Safety Resources (part 4)

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler-safety-resources-3.md) · [Overview](./scheduler.md) · [Next →](./scheduler.md)

## Reaping

A run is reaped when **its bead goes closed** — which only its own pane can do.
`bd` is the authority; a pane may also announce itself finished with
`shachar done`, which saves a polling round but proves nothing on its
own. Reaping closes the pane, removes the worktree (subject to the molecule
guard below), and archives the journal, which frees the slot for the next bead
in the same tick. The scheduler only
signals or closes a run's pane when it is a worker pane of this fleet (a worker
candidate in one of this fleet's own worker tabs); a pane in another fleet's
worker tab is left alone. A fleet with no worker tabs of its own closes nothing
automatically. The operator command `shachar release` is broader on the tab: it
accepts a worker candidate in any fleet's worker tab, not only this fleet's.
A worker candidate is a pane that can host a worker: on zellij, a
pane that is not a plugin (such as the tab or status bar), is selectable, and
is not suppressed (hidden); on herdr, every pane; on herdr-core, every hc
terminal carrying the fleet's `shachar.fleet` and a `shachar.bead` label is a
candidate for adoption. A recorded wrapper pid is signalled only when its
environment names the run's pane through the active backend's pane variable
(`HC_TERMINAL_ID` on herdr-core); otherwise the pane is closed directly (see
[Reaping goes headless too](scheduler-conductor.md)). The home pane is always
protected. Any other non-worker pane is left open and reported as a
`pane-kept` tick action, while reaping continues normally. On the open-bead
path, a forced usage handoff already asked on such a pane is not a `pane-kept`
action: it stays pending, leaves the bead as it is, and is listed in the tick report's
`stuck_handoffs` — except a pane outside this fleet's worker tabs (every pane, on
a fleet with none) whose worker has reported exiting, which that tick's reconcile marks lost and the
next tick finishes untouched (see
[Usage throttle](./scheduler-usage-throttle.md)). If the bead has already
closed, the handoff instead goes through the close path: the pane is still
refused (a non-worker pane is reported as `pane-kept`; the home pane is left
silently), and the handoff is dropped.

`reap.require_pr_merged = true` additionally holds a pane whose bead closed
without its pull request landing — a guard against a run that gives up untidily.
It is off by default, because a closed bead is the agreed completion signal.
"Landed" follows the run's resolved lifecycle `terminal_gate`, recorded on
`run.claimed` (`terminal_gate`; a claim without it resolves the gate from the
lifecycle declaration): `merged-pr` needs a merged pull request, `ready-pr` a
merged one or an open, non-draft one whose CI is not failing, `draft-pr` any
pull request, and `commit` none. A lifecycle that does not resolve is reported
and held to the `merged-pr` condition.
A research run (one dispatched from a hub dashboard request) is not held by
`reap.require_pr_merged`: Research opens no run pull request. By mode, an
initial publish releases the converted goal to `open`, an amendment publish
closes it, and abandon releases it; the run is reaped once its worker has exited
and `bd` no longer shows the bead `in_progress` (see
[Hub dashboard](./scheduler-web.md#the-completion-rule)).

**No-PR retention limitation.** An evidence-only maintenance success opens no
pull request, so with `reap.require_pr_merged = true` its closed run is never
culled: the hold has no pull request to wait for, and the scheduler does not
release it. Each tick logs `<run>: bead is closed but its pull request is not
merged; not culling (reap.require_pr_merged)` (`prGateUnmet` in `reap.go`). The option
therefore retains that pane and worktree until an operator decides otherwise.
The requester approved this known limitation, with no exemption, when the
capability plan was published (recorded on capability epic `tevel-a5lkvv.11`).
That approval covers this limitation only. The reap code is unchanged. A fleet
that runs evidence-only maintenance consolidations should leave the option off.
The route itself is described in
[`docs/agent-tooling.md`](./agent-tooling.md#maintenance-evidence-route-the-full-contract).

**Retained-run operator handoff.** To release a run held by this limitation:

1. Confirm in the run's report that the goal bead is closed with an
   evidence-only success, and that the merge slot closed evidence-accepted.
2. Release it with `shachar release --run <goal bead> --keep-bead --reason
   "<why>"`. `--keep-bead` is required: without it the release hands the bead
   back, which sets its status to `open` and reopens the closed goal.
3. Add `--remove-worktree` only after confirming the worktree holds nothing to
   keep. Durable evidence lives under the Git common directory, not in the
   worktree.

CI state is still read, for pane titles and the tick report. Because a
fine-grained PAT cannot read check-runs (`checks:read` is GitHub-App-only), it
comes from two sources — the combined **statuses** endpoint for external
reporters and `gh run list` for Actions — merged pessimistically, with "no
reporter has said anything yet" landing on `unknown` rather than green.

### The build molecule guard

A Build run closes its goal bead in Phase 8, before deploy, the issue comment
and the report, so a closed bead does not by itself mean its pane has finished.
Reap holds a bead-closed run (tick action `reap-held`: no pane signal, no
`run.reaped`, no archive) while both of these hold:

- its pane is live and its worker has neither exited nor reported `shachar done`
  (`worker.completed`); and
- a molecule the run declared with `shachar molecule --root` is not shown closed
  by `bd`. A root `bd` reports not found (a burned wisp: a Build molecule is
  burned at the end of its workflow) counts as finished, like a closed one; a
  root whose read fails any other way counts as open.

The hold is bounded. Once the pane has been quiet for its spawn budget (the
`spawn_budget_seconds` on its current attach record, else
`[spawn_budget] default_seconds`), reap culls it anyway (`reap-hold-expired`).
`run.reaped` then carries `hold_expired`, `open_molecule`, `quiet_seconds` and
`budget_seconds`. A run whose quiet cannot be measured counts as expired. The
spawn-budget backstop, park and the stall marker do not apply to bead-closed
runs, so this bound is the hold's only one.

With `[worktree] remove_on_archive`, reap removes a reaped run's worktree only
when every molecule the run declared reads closed or no longer exists in `bd`,
or when the path is already gone (the prune teardown still runs and reports
`worktree-removed`). Otherwise it reports `worktree-kept` and leaves the
worktree for the worktree sweep, which removes it once the bead is closed (see
[Worktree lifecycle](./scheduler.md#worktree-lifecycle)). The removal never forces: git refuses a tree
with any modified or untracked file, and reap then reports `worktree-kept`
(`uncommitted changes`, with git's reason) and leaves the tree for the worktree
sweep, which saves them before removing the tree, with no error; a late commit stays on the run's branch. A
parked, blocked or exhausted run keeps its worktree: park never removes one.

### The worktree sweep

The worktree sweep removes what reap leaves behind. Its three keys sit under
`[worktree]`. `sweep_enabled` (default true) gates the scheduler's sweep, the loop's and a
hand-run `shachar tick`'s; `shachar worktrees --apply` runs regardless. `sweep_grace_days` (whole days,
default 7) is the wait, counted from the bead's close, before unmerged or dirty
work is saved and its tree removed, and the age at which untouched scratch goes;
0 means no wait. `sweep_ref_retention_days` (whole days, default 30) is the age
at which a saved hidden ref under `refs/lotan/reaped/` (or legacy `refs/shachar/reaped/`) is deleted. A negative
day value fails the config load, naming `worktree.sweep_grace_days` or
`worktree.sweep_ref_retention_days`. `remove_on_archive` keeps its meaning and
default, governs only reap's removal and does not gate the sweep.

The loop runs the sweep after reap and before spawn, at most once per 15 minutes
per scheduler process. A hand-run `shachar tick` that no conductor serves is a
fresh process and sweeps on every run. `shachar release --remove-worktree` is the separate
manual removal and is not part of the sweep.
