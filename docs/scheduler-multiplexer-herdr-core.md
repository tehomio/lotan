# Scheduler: Multiplexer backends: herdr-core

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler-multiplexer-herdr.md) · [Overview](./scheduler.md) · [Next →](./scheduler.md)

## What the herdr-core backend is

herdr-core is the third backend behind the `internal/multiplexer` contract,
beside zellij and [herdr](./scheduler-multiplexer-herdr.md). `lotan` drives
the `hc` CLI of herdr-core on the scheduler host (`internal/herdrcore`); it
never speaks to herdr-core on another machine. herdr stays fully supported and
unchanged. The reasons for one backend-neutral contract with an adapter per
multiplexer are in
[`.agents/docs/decisions/shachar-multiplexer-backends.md`](../.agents/docs/decisions/shachar-multiplexer-backends.md).

hc has flat terminals, not tabs and panes. **Each worker is one hc terminal**,
started with `hc run --bg --no-parent --no-notify`:

- **No parent.** The worker is not a child of the scheduler's terminal, so it
  outlives that terminal. A scheduler restart leaves the workers running for
  the next scheduler to adopt.
- **No notes.** hc types nothing into the scheduler's terminal or any agent's.
- **Run directly.** hc execs the worker's command; it is never typed into a
  shell, so there is no shell quoting to get wrong.

Every grouping the scheduler uses (the fleet, the worker tab, the pane title)
is carried by terminal labels, so a restarted scheduler rebuilds all of it from
hc state alone.

## Backend selection

The `--multiplexer auto|zellij|herdr|herdr-core` global option wins over
`[multiplexer] backend` in configuration (default `"auto"`). `[multiplexer]
backend` accepts the same four values, case- and space-insensitively, so
`" Herdr-Core "` loads as `herdr-core`. A value of `auto`, from either place,
falls through to the environment, in this order:

1. `HC_TERMINAL_ID` present → herdr-core;
2. else `HERDR_ENV` present → herdr;
3. else `ZELLIJ` present → zellij;
4. else zellij.

Environment variables count by presence, not value. `auto` therefore picks
herdr-core for a `lotan` started from an hc terminal, and only then looks for
herdr and zellij. To pin the backend, set `[multiplexer] backend` in your own
home-local layer (the `local_config` path `lotan config --paths` prints), or pass `--multiplexer`; the shared
`.agents/scheduler.toml` stays on `auto`.

A conductor (`loop`, `serve`, `attach`) prints one stderr line at start naming
the backend, how it was chosen and the hc terminal it runs in. When `auto`
decided from the environment it reads
`lotan: multiplexer herdr-core (auto: HC_TERMINAL_ID is set), terminal "t7"`
(source `env-herdr-core`). When `--multiplexer` or `[multiplexer] backend`
decided, the parenthesised source is that option instead; a conductor run with
no `HC_TERMINAL_ID` prints `terminal (none)`. The terminal address is scrubbed
of control characters and capped before it is printed. herdr-core has no
session or socket in this line.

### The precedence trap

A zellij or herdr server started **inside** an hc terminal hands
`HC_TERMINAL_ID` to every pane it creates. A `lotan` started in such a pane
sees `HC_TERMINAL_ID` as well as `ZELLIJ` or `HERDR_ENV`, and `auto` picks
herdr-core there, not the multiplexer the pane belongs to. Force the backend
you mean with `--multiplexer zellij` or `--multiplexer herdr`, or with
`[multiplexer] backend`; both beat the environment.

## Labels

Every label is an hc `key=value` label on a terminal.

| Label | Written by | Meaning |
| --- | --- | --- |
| `shachar.fleet` | the operator, on the home terminal; the scheduler, on every worker | The fleet name. On the home terminal it is the source of the fleet name and carries no attention markers. |
| `shachar.bead` | the scheduler when it spawns or retitles a worker | The worker's pane title, verbatim. A terminal that carries it and `shachar.fleet` is a worker the scheduler may adopt. |
| `shachar.attention` | the scheduler, on the home terminal | The attention markers of the fleet name, cleared when there are none. |
| `herdr.space` | the operator, on the home terminal; written by the scheduler on each worker and managed supervisor | The herdr-app space the terminal appears in. Resolved in order from local-only `[multiplexer] space`, the live home terminal's `herdr.space` label, or `LOTAN_HERDR_SPACE`; omitted when none is set. |
| `herdr.tab` | the scheduler, on each worker and managed supervisor | The tab id (`tab-<hex>`). herdr-app shows the terminal in that tab. |
| `task` | the scheduler, on each worker (the pane title, including attention markers like `[NEEDS INPUT]` and `[STALLED]`) and managed supervisor; `bead_tracker.py claim`, on its own terminal | The display title herdr-app shows, including over SSH where `herdr-app do tab.rename` cannot run. Display-only: nothing reads it back. |

The scheduler also writes `shachar.tab_name` and `shachar.tab_seq` (the worker
tab's name and creation order) on every worker, and `shachar.close_on_exit` on
a worker that should be removed when its program exits. These exist so a
restart can rebuild tabs from labels.

Each of the six `shachar.*` labels (`fleet`, `bead`, `attention`, `tab_name`,
`tab_seq`, `close_on_exit`) has a `lotan.*` spelling. The scheduler reads the
`lotan.*` label when a terminal carries it and the `shachar.*` one otherwise,
so workers of either spelling are adopted. It writes new workers in the
namespace of the home terminal's fleet label: `lotan.*` once the home terminal
carries `lotan.fleet` (`hc label <home terminal> lotan.fleet=<name>`), else
`shachar.*`; relabelling an existing terminal keeps that terminal's own
spelling.

## Layout in herdr-app

herdr-app renders spaces › tabs › panes over hc terminals. A terminal labelled
`herdr.space=<id>` and `herdr.tab=<id>` appears there, in every connected
window, local or over SSH. An id herdr-app does not know becomes a new space or
tab named by number. lotan writes only the labels; it never writes herdr-app's
layout document.

- **Space.** Workers and managed supervisors (`lotan supervisor start` / `lotan up`) resolve `herdr.space` in this order:
  1. explicit local-only `[multiplexer] space` in `~/.lotan/config.toml` or `~/.lotan/repos/<key>/config.toml` (trimmed; newlines and control characters refused);
  2. the live home terminal's `herdr.space` label via `$HC_TERMINAL_ID`;
  3. the `LOTAN_HERDR_SPACE` environment variable fallback.

  `lotan service install` and detached `lotan drain start` capture the spawning terminal's `herdr.space` into `LOTAN_HERDR_SPACE` (best effort, preserving any value already set in the environment), so daemonized `lotan serve` conductors keep placing workers in that workspace even after the spawning terminal closes or the host reboots. Managed supervisors also carry a fresh `herdr.tab` (with best-effort `herdr-app` tab naming) alongside `lotan.supervisor` and `task`, without joining any fleet (`lotan.fleet` / `lotan.bead` remain absent).
- **Attention states over SSH.** Because `lotan serve` has no home terminal and `herdr-app do tab.rename` only reaches a local window, active workers surface `[NEEDS INPUT]`, `[STALLED]`, and PR-waiting markers directly on their `task` label (via `RenamePane`), while surviving worker tabs also record fleet-wide attention markers (including `[BLOCKED]` and `[EXHAUSTED]` for parked runs) on `lotan.tab_name`.
- **Worker tabs are `<base><slaves_tab_suffix>-N`.** With the default suffix,
  base `Agentic` gives `Agentic-slaves-1`, `Agentic-slaves-2`, …. The base is
  the home terminal's fleet name; N is the smallest unused number starting at 1.
- **Packing.** Each worker tab holds at most `[multiplexer] panes_per_tab`
  workers (default `2`). A spawn goes to the first worker tab with a free slot,
  and a new tab is created only when every existing one is full.
- **The total cap is unchanged.** `[zellij] max_panes` is the fleet's total
  worker cap, as on herdr; `panes_per_tab` only decides how workers spread over
  tabs.
- **A tab lives as long as its workers.** A tab exists from its creation until
  its last worker terminal is released, and is created again when a worker
  needs it. There is no console pane.
- **Tab naming is best effort.** After the first worker of a tab starts, the
  scheduler runs `herdr-app status` and, only when a herdr-app window answers on
  the scheduler host, one `herdr-app do tab.rename`. With no window, or no
  `herdr-app` executable, naming is skipped silently and never fails the spawn.
  Structural commands reach only a window on the same host, so an operator who
  only watches over SSH still sees the tabs, named by number.

## Fleet identity

The fleet name comes from the `shachar.fleet` label on the **home terminal**.
Name the fleet before starting the scheduler there:

```sh
hc label <home terminal> shachar.fleet=<name>
```

The label holds the bare name. Attention markers go to `shachar.attention`, so
a rename that adds or clears markers never changes `shachar.fleet`; renaming the
fleet itself relabels the fleet's live workers too.

A home terminal with no `shachar.fleet` (or `lotan.fleet`) label has no fleet name, and a name a
registration cannot carry counts as none. The `loop` does not refuse either: it
registers under the default tab base: the repository root's directory name
(else `Lotan`). Relabelling the home terminal with `shachar.fleet=<name>` and
restarting the `loop` updates the stored `tab_base`. `lotan serve` needs no home
terminal; it names the base with `--tab`.

## Release, adoption and server identity

- **Release** is `hc kill` (skipped for a terminal that already finished)
  followed by `hc rm`, so a released worker's hc terminal no longer exists, and
  when it was its tab's last worker the tab is gone. A terminal that is already
  gone counts as released. A terminal without both `shachar.fleet` and
  `shachar.bead` is refused and left alone: release never touches a terminal
  the scheduler did not start.
- **Adoption is by label.** Only terminals carrying the fleet's `shachar.fleet`
  and a `shachar.bead` label are adopted. A terminal with `shachar.fleet` but no
  `shachar.bead` is never adopted. A finished worker is not a live worker.
- **Server identity** is `core.id` plus `holder.instance` from `hc server
  status --json`, a per-core-process token that changes when the hc core
  restarts. The endpoint is `hc:<HC_TERMINAL_SOCKET>`, or `hc:default` when that
  is unset.
- **`tab_id` is a JSON string.** `run.spawned`, `run.revived` and `run.adopted`
  carry the worker tab's id as a string (an opaque `tab-<hex>`, never a decimal
  number), as on herdr.

## The claim sets the task label

Inside an hc terminal (`HC_TERMINAL_ID` set), `bead_tracker.py claim --workflow
<workflow>` runs `hc label <terminal> task=<workflow>: <bead>`, so herdr-app
shows what the terminal is working on. It is best effort and display-only: a
failed label, or no `hc` on `PATH`, changes neither the claim's result nor its
exit status, and the failure is reported in the claim's JSON as `hc_label` and
`hc_label_detail`. It writes no label key other than `task`, and runs
independently of the herdr pane rename when both `HERDR_PANE_ID` and
`HC_TERMINAL_ID` are set. Without `--workflow`, or outside an hc terminal, no hc
command runs.

## No sessions

herdr-core has no sessions. `--session` and `[zellij] session` are accepted on
herdr-core and are never passed to any hc command, so a value left over from
zellij or herdr does no harm. See [Session selection](./scheduler-multiplexer-herdr.md#session-selection)
for how the other backends use them.

## Probing hc safely

Your shell may inherit `HC_TERMINAL_ID`, `HERDR_ENV` or `ZELLIJ` from the
terminal the scheduler runs in. Do not run mutating `hc`, `herdr` or `zellij`
commands from it against a live fleet. Unit tests never need a live hc: they use
`multiplexer.Fake` or the recording `herdrcore.FakeHC`.
