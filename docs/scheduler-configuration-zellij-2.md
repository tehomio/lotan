# Scheduler: Configuration Zellij (part 2)

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler-configuration-zellij-1.md) · [Overview](./scheduler.md) · [Next →](./scheduler-configuration-zellij-3.md)


## Residual TOCTOU race

The only accepted shape left is the TOCTOU swap between the check and the
copy — a symlink swapped into an intermediate directory component after the
resolve and before the write — on the same reasoning as before: an attacker
who can win that race can read the credential by an easier route. A link
swapped in at the leaf is not in that window: the target is created
exclusively (`O_CREAT|O_EXCL|O_NOFOLLOW`), which refuses any entry already
there and never follows one (`tevel-m9zu6.177`).

## Pane model journal fields

Whenever a Build `[worker] command` or a Research `research_command` uses
`{model}` or `{effort}` (persona resolution ran), `run.spawned` carries the `persona`, `model` and `persona_source`
keys, plus `effort` under the condition in its row (see
[`orchestrator_persona`](./scheduler-configuration-zellij-1.md)):

| Key | Value |
|---|---|
| `persona` | the persona the pane started on: the orchestrator persona (`[worker] orchestrator_persona`) for Build, `[worker] research_persona` for Research |
| `model` | the persona's binding model (the route substituted for `{model}` when the command uses it) |
| `persona_source` | `orchestrator` for every new Build spawn, `research` for every new Research spawn |
| `effort` | the persona's binding thinking value (the value substituted for `{effort}`); only when the command uses {effort} |
| `provider` | the auth key of the provider the pane runs on (`anthropic`, `google-ai-ultra`, or another listed key); every Build and scheduler-dispatched Research `run.spawned` and `run.revived` carries it; a run journaled before the change has none and reads as `anthropic` |
| `tier` | the spawned persona's resolved tier name; on `run.spawned` only, and omitted when the persona has no tier (never on `run.revived`) |
| `cross_family` | `true` iff another listed `[usage] auth_keys` provider is discovered, not halted in this tick's throttle orders, and routable for the pane's persona (for Pi settings, also has a `subagents.reviewerBindings` entry on that provider; any provider besides the pane's own, including `google-ai-ultra`); `false` in API billing mode (`[usage] mode = "api"`), or when the throttle orders are absent; every Build `run.spawned` and `run.revived` and every scheduler-dispatched Research `run.spawned` and `run.revived` carries it; a run journaled before the change has none (see [Pane model](./scheduler.md#pane-model)) |

A Research run journals `provider` and `cross_family` always, and `persona`, `model`, `effort` and `persona_source` only when its `research_command` uses `{model}` or `{effort}` (persona `[worker] research_persona`), and a Build command using neither `{model}` nor `{effort}` journals none of `persona`, `model`, `effort` or `persona_source`. A command without {effort} journals no effort.

New spawns write no `label` or `fallback` `persona_source` and no `fallback_reason`. Those values (`persona_source` `label` or `fallback`, and `fallback_reason` `none`, `multiple`, `invalid` or `unbound`) appear only in journals written before the orchestrator persona replaced the label, and readers accept both generations; the keys are informational and never change how a run folds.

Fleet panel 48 counts a Research `false` under the label `research`. See [Pane model](./scheduler.md#pane-model).

`[stall]` configures [stalled-pane detection](scheduler-input-failures-2.md#stalled-panes):

| Key | Default | Meaning |
|---|---|---|
| `enabled` | `true` | `false` turns the check off entirely — the scheduler never reads a pane's content — and retracts any `[STALLED]` marker already recorded, on the next tick |
| `grace_seconds` | `900` | how long a pane may go with nothing journalled by its own agent before the scheduler even looks at its screen. `0` disables the check, same as `enabled = false` |
| `first_report_grace_seconds` | `180` | the shorter grace for a pane whose agent has reported nothing since its spawn or revive (the wrapper's own `worker.started`, `worker.limits`, `worker.sandbox`, `worker.usage`, `worker.finished` and `worker.failed` do not count) — catches an agent stuck before its first report, e.g. at a harness project-trust prompt, in minutes. Same screen confirmation; never applies to an adopted pane; `0`, a negative value, or any value ≥ `grace_seconds`, leaves `grace_seconds` alone |
| `settle_seconds` | `3` | the gap between the two viewport samples that decide whether the screen is moving. Unlike the keys above, `0` is **not** an off switch — it samples twice back to back, which almost always matches and makes the check maximally trigger-happy. A negative, non-finite, or implausibly large value is rejected at config load |

`grace_seconds` defaults generous on purpose: a late `[STALLED]` is a nuisance,
but a false one on a working pane teaches whoever reads the tab bar to ignore
the marker, which destroys the one signal this mechanism exists to create. The first-report grace can be short because,
before its first report, a working harness is still repainting, while a prompt
it cannot answer is a static screen.

`[compact]` configures
[resetting the supervisor's pane](scheduler-context-maintenance-1.md#resetting-the-supervisors-pane)
and its human-gate alert:

| Key | Default | Meaning |
|---|---|---|
| `enabled`                 | `false`  | the only assertion that an *agent*, not a shell, is reading the home pane. Off means the loop never reads and never writes it. A harness binding, like the three below. It also gates the human-gate alert: off, no alert is typed and the tick report, `human_gated` and the WARN line remain. The alert has no key of its own and reuses `settle_poll_seconds` and `settle_timeout_seconds` |
| `reset_line`              | `/clear` | the line typed to reset that agent's context |
| `skill_command`           | `""`     | how that agent is told to load this runbook, typed at the head of the brief. Empty still briefs, but leaves a reset agent to find the runbook on its own |
| `tokens_command`          | `[]`     | argv of a command printing the pane's context size in tokens on stdout, run with `TEVEL_SCHEDULER_COMPACT_NONCE` set to the last brief's marker. Empty leaves the token ceiling unenforced |
| `on_bead_closed`          | `true`   | reset when a bead closes — the checkpoint trigger |
| `token_threshold`         | `100000` | reset when the probe reports at least this many tokens, whether or not anything closed. Enforced only with `tokens_command` bound |
| `settle_poll_seconds`     | `1`      | the gap between the two viewport samples that decide whether the pane is moving — before the reset ("is it mid-turn?") and after it ("has it come back?"). `0` skips both looks |
| `settle_timeout_seconds`  | `60`     | how long to keep sampling. Before the reset, a pane still moving at the timeout defers it; after, the brief goes in anyway and says the pane never settled |
| `cooldown_seconds`        | `300`    | how long after a reset the next one is refused. Beads closing inside the window accumulate and are named by the next brief |

`[prompts]` configures
[noticing that the instructions changed](scheduler-context-maintenance-2.md#when-the-instructions-change). Entries
are repo-relative and may be globs; an empty list is that half's off switch:

| Key | Default | Meaning |
|---|---|---|
| `supervisor` | `[".lotan/skills/lotan-scheduler.md", ".lotan/skills/lotan-drain.md"]` (committed) | the runbooks the home-pane agent reads: the scheduler's and the [drain list](scheduler-drains.md)'s. A change resets that pane, subject to `[compact]` |
| `worker`     | `[".lotan/workflows/lotan-build.md", ".beads/formulas/lotan-build.formula.toml", ".beads/formulas/lotan-build-direct.formula.toml"]` | what a pane's agent was told to do. A change briefs every tracked pane once. `[worker] command` and the scheduler's own injected sentences are always included, whatever is listed |

`[refresh]` configures
[refreshing live checkouts](scheduler-checkout-refresh.md#refreshing-live-checkouts):

| Key | Default | Meaning |
|---|---|---|
| `enabled`           | `true`                                                           | `false` turns the phase off entirely — the loop never fetches and never moves a branch |
| `interval_seconds`  | `300`                                                            | seconds between **fetches**, per fleet, not per tick: a tick is 30 seconds and this is a network round trip. `0` is the other off switch, and keeps the settings below |
| `paths`             | `[".lotan", ".beads/formulas", "AGENTS.md"]` | git pathspecs a commit must touch to be worth moving a branch for. An empty list is **refused** at load whenever the phase is on, not read as "watch nothing" — see above |
| `include_repo_root` | `true`                                                           | also fast-forward the checkout the scheduler itself runs from, under the stricter rule above |
| `main_sync_timeout_seconds` | `600`                                                    | seconds the short-lived LLM `main-sync` pane gets to merge the base ref into the primary checkout before the scheduler gives up, leaves the pane open and backs off that head/base SHA pair. `0` or negative disables spawning the pane (deterministic fast-forward and clean merge stay on); `nan`/`inf` are refused at load. Committable in `.agents/lotan.toml` |

The remote and the branch are derived from `worktree.base_ref` (`origin/main` →
fetch `origin`, fast-forward the repo root only while it is on `main`), so they
can never disagree with the ref the worktrees are actually cut from. A
`base_ref` that begins with `-` is refused by this phase rather than passed to
git, because no legitimate ref or remote begins with one and git can read such
a word as an option. The two guards differ in reach on purpose — the fetch
tests the *derived remote*, the per-target pass tests the *whole ref* — so a
`base_ref` like `--foo`, whose derived remote falls back to `origin`, leaves
the fetch ordinary and is refused only per target: see
[Refreshing live checkouts](scheduler-checkout-refresh.md#refreshing-live-checkouts).

`poll_interval_seconds` is refused at load when it is negative, `nan`, `inf`,
or over one day. `stall.settle_seconds` is now checked by that same shared
helper, which **widens** what it refuses: it previously rejected only a
negative value, and now rejects `nan`, `inf`, and anything over a day too.
That is a real behaviour change: both keys are slept on
directly, so a `settle_seconds` of `1e9` stalled a tick for thirty years
exactly as a `poll_interval_seconds` of `1e9` would. `--interval` gets the
identical check, because it
overrides the config value directly and never passes through these layers at
all; a check that lived only in the config loader would leave that flag free
to hang or crash the loop's own sleep. See
[When a tick throws](scheduler-pane-state-2.md#when-a-tick-throws) for what a bad value that got past
this bound would otherwise have done.

## Zellij specifics

Verified against zellij 0.44:

- `new-pane --tab-id N` spawns into a non-active tab and prints the new pane
  id, so spawning never steals focus.
- `rename-pane -p <id>` / `rename-tab -t <id>` target by id, and an explicitly
  set pane name **outranks** any OSC title the process inside later emits —
  which matters, because agent CLIs retitle their own panes constantly.
- `close-pane` has **no** id form, and — the harder fact, verified against
  0.44.3 — it is a **silent no-op with zero clients attached**: it closes the
  *requesting client's* focused pane, so with nobody attached
  `focus-pane-id` returns `0`, `close-pane` returns `0`, and the pane is still
  there. Culling therefore no longer relies on it as the primary path. Every
  scheduler-spawned pane is now created with `--close-on-exit`, which ties the
  pane's lifetime to the process running inside it instead of to zellij's own
  bookkeeping; the wrapper process is made to *linger* after the agent exits
  so the pane still
  shows the agent's last output, exactly as an un-closed pane does today, and
  reaping becomes **terminating the wrapper** (`SIGTERM`) — which works with
  zero clients attached, and works attached too — but only for a recorded pid
  whose environment names the pane (see
  [Reaping goes headless too](scheduler-conductor.md)). The pane's
  disappearance is asserted only from the *next* zellij snapshot, never from
  the terminate call's own result, for the same reason `close-pane`'s exit code
  cannot be trusted here. The old focus-close-restore dance survives as the
  fallback for a run with no known wrapper pid — a pane that predates this
  change, or one adopted from its title alone — and it only works when a client
  is attached, which is the only case those panes can be in. A run whose
  recorded wrapper pid is untied (`internal/terminate`'s tie check) takes the
  same fallback, but with zero clients attached the close-pane fallback does
  nothing: an untied pane in a headless session stays open and is reported as
  `closed pane P directly (<reason>)`, the reason being `wrapper N is already gone` or `wrapper pid N is not tied to pane P`. **That fallback is now the
  only remaining path that disturbs focus**; the terminate path never touches
  it.
- `dump-screen -p <id>` prints a non-focused pane's current viewport to stdout
  — the same no-focus property `rename-pane -p` and `write-chars -p` already
  rely on — which is what makes [stall detection](scheduler-input-failures-2.md#stalled-panes) safe to run
  against a pane the scheduler must never disturb. For a **well-formed id whose
  pane no longer exists**, it still exits `0` and prints a single newline
  rather than erroring — a dead pane's dump is therefore byte-identical
  forever, which looks exactly like a stall. Phase 1 (reconcile panes) covers
  most of that: a pane already gone when the tick takes its snapshot is marked
  `lost`, and a `lost` run is excluded from judgment and handled by revive
  instead. What it cannot cover is a pane that dies *between* that snapshot and
  the stall phase's dump — such a pane is marked `[STALLED]` for one tick. That
  is deliberate and self-healing rather than a defect: the next tick's
  reconcile marks the run `lost`, which clears the stall along with the rest of
  what the vanished pane's screen was evidence for.

On zellij, a `loop` anchors on `$ZELLIJ_PANE_ID` and refuses to start from
inside its own `-slaves` tab, since the home tab names that tab. A [conductor](scheduler-conductor.md#one-conductor-one-fleet) on zellij anchors on the zellij
**session** instead (`--session`, `[zellij] session`, or the ambient one),
which is what lets it act on tabs and panes headlessly — `serve` needs no pane
at all, and `attach` needs one only to know which pane to stamp as the fleet's
supervisor. On herdr the anchor is `$HERDR_PANE_ID` and the home pane's
workspace label, and a fleet refuses to start from inside one of its own
`<base>-slaves-N` worker tabs — see
[Multiplexer backends: herdr](scheduler-multiplexer-herdr.md). On herdr-core the
anchor is `$HC_TERMINAL_ID` and the home terminal's `shachar.fleet` label — see
[Multiplexer backends: herdr-core](scheduler-multiplexer-herdr-core.md).

`attach` and `compact` check the zellij home pane against the bound session
(`--session`, else `[zellij] session`, else the ambient one) before stamping or
typing anything, and both refuse a `$ZELLIJ_PANE_ID` that belongs to another
session. When `ZELLIJ_SESSION_NAME` is set and differs from the bound session,
`zellij.CLI.HomePaneID` refuses first, with no zellij call of its own:
`home pane is in zellij session "<ambient>", not the bound session "<bound>" —
run this from a pane inside the session it should live in`. Zellij pane ids
repeat across sessions, so membership alone cannot tell them apart. Otherwise
the pane must appear in the bound session's `list-panes` snapshot, or it is
refused as `home pane "terminal_<id>" is not in this multiplexer session — run
the scheduler from the pane it should live in`. A snapshot that cannot be read
is refused too. Each refusal exits `2`.
