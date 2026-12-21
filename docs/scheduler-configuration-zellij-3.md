# Scheduler: Configuration Zellij (part 3)

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler-configuration-zellij-2.md) · [Overview](./scheduler.md) · [Next →](./scheduler-multiplexer-herdr.md)

## Layout

On zellij, the fleet's on-screen layout is a home tab plus its
`<home tab>-slaves` tab. A [headless fleet](scheduler-conductor.md#one-conductor-one-fleet)
(`serve`, or a registration with no live pane) on zellij has **no home tab at
all** — there is nothing to retitle and no focus to protect — and shows up only
as its `<tab_base>-slaves` tab, holding its worker panes and the permanent
console pane. `attach`ing to it later adds the home tab back.

On herdr the workspace is the home. Workers live in `<base>-slaves-N` tabs
inside it, with at most `[multiplexer] panes_per_tab` workers each. A headless
fleet's workspace is found by its tab base, or created when none exists. See
[Multiplexer backends: herdr](scheduler-multiplexer-herdr.md).

On herdr-core the home is a terminal. Workers are terminals grouped into
`<base>-slaves-N` tabs, which herdr-app shows through terminal labels. See
[Multiplexer backends: herdr-core](scheduler-multiplexer-herdr-core.md).

| Package (`internal/…`) | Responsibility |
|---|---|
| `config` | Layered TOML configuration, strictly validated |
| `events` / `journal` | The event vocabulary and locked append-only JSONL |
| `model` | `RunState`, `Board`, and `Replay` — journals in, state out |
| `store` | Loads the board by replaying every run's journal |
| `health` | Whether the loop's own ticks are getting through, and the record of it |
| `selection` / `drains` | Which beads the [drain list](scheduler-drains.md) admits, and why the rest were not |
| `naming` | Pane/tab title rendering *and* parsing |
| `zellij` / `herdr` / `herdrcore` (behind `multiplexer`) | The multiplexer control surfaces |
| `beads` / `github` / `worktrees` | `bd`, `gh`, and `git worktree`. Neither client can merge or close — that is enforced by omission |
| `worktreesweep` | The worktree sweep: Plan reads which trees, workflow dirs, scratch and hidden refs may go; Apply removes them under a lock, saving unmerged work under `refs/lotan/reaped/` (legacy `refs/shachar/reaped/` is still listed and expired; see [Worktree lifecycle](scheduler.md#worktree-lifecycle)) |
| `scheduler` | The reconcile loop: phase 0 attributes run ownership before anything else touches the board; 0.5 [usage-throttle handoffs](scheduler-usage-throttle.md); 3.5 the park phase that culls blocked and exhausted runs' panes (see [Blocked runs](scheduler-input-failures-1.md#blocked-runs)); phase 8 [wedged-pane detection](scheduler-input-failures-3.md#wedged-panes); phase 9 [dead-worker detection](scheduler-safety-resources-1.md#dead-workers); 10.5 [the worktree sweep](scheduler.md#worktree-lifecycle); 10.6 disk hygiene (`disk.go`: reclaim first, then hold new spawns and hub-worker leases while a mount stays below the `[disk]` hard floor, journalling `disk.hold_entered` / `disk.hold_cleared`); phase 13 [the refresh](scheduler-checkout-refresh.md#refreshing-live-checkouts); 13b the interval tracker commit (`trackerphase.go`; see the [`[tracker]` section](scheduler-configuration-zellij-1.md#tracker)). The code is authoritative for the phase list |
| `worker` | The wrapper that occupies a pane |
| `compact` | The one mechanism that reaches *up*: [resetting the supervisor's own pane](scheduler-context-maintenance-1.md#resetting-the-supervisors-pane) and briefing what comes up in it |
| `prompts` | Fingerprinting what each audience was *told*, so [an edited instruction](scheduler-context-maintenance-2.md#when-the-instructions-change) reaches a running fleet |
| `refresh` | Fetching, and [rebasing the live checkouts](scheduler-checkout-refresh.md#refreshing-live-checkouts) that fell behind on agent-facing files — so the notice `prompts` sends points at files that actually moved |
| `telemetry` / `journalotel` / `sessiontrace` | OpenTelemetry export of ticks, sessions and metrics (see [Telemetry](scheduler-package-notes.md#telemetry)) |
| `archive` | Summaries and moving finished runs out of `runs/` |
| `reload` | Noticing a changed binary or configuration, and refusing to restart into a broken one |
| `internal/cli` | The command surface shared by both audiences |
| `conductor` | [One conductor, one fleet](scheduler-conductor.md#one-conductor-one-fleet): registration, election, usage role, cadence, ceiling, headless anchor, reaping |
| `fleets` | The registry: the one registration per repository, scan/register/stamp |
| `election` | The `flock` election and the follower's report fan-out/tail |
| `terminate` | Sending a wrapper `SIGTERM` and classifying the outcome, for headless reap |

Every external tool goes through a single injected `Runner` seam, which is what
lets the whole reconcile loop be tested with no terminal multiplexer, no
network, and no `bd`.
