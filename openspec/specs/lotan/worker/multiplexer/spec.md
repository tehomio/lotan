# lotan/worker/multiplexer Specification

## Purpose
Backend-neutral worker pane contract across `zellij`, `herdr`, `herdr-core`, `tmux`, and `headless` multiplexers, tab lifecycle, terminal labeling, interactive supervisor panes, and `PaneDigest` screen hashing.

## Requirements
### Requirement: Backend-neutral pane contract (R1)

The scheduler SHALL drive worker panes only through a backend-neutral multiplexer contract in which pane ids and tab ids are opaque strings. Only a backend's adapter SHALL know their shape. An id that is not in the backend's shape SHALL be refused and never coerced to another id.

#### Scenario: A foreign tab id is refused

- **WHEN** the zellij adapter is asked to spawn into tab `w1:t2`
- **THEN** the call is refused with a zellij error, and no pane is created in tab 0 or in any other tab

### Requirement: The zellij layout is unchanged (R2)

On zellij the scheduler SHALL keep today's layout and behaviour exactly: one `<home tab><slaves_tab_suffix>` tab holding a console pane and up to `max_panes` workers, with identical command argv, tab and pane names, journal bytes, report JSON and refusals.

#### Scenario: Pre-existing suites pass through the adapter

- **WHEN** the scheduler, conductor, compactor and command suites that existed before this change run against the zellij adapter
- **THEN** they pass with no change to any asserted value
- **AND** `run.spawned` still carries an integer `tab_id`, and the journalled note still reads `created tab "<name>" (id <N>)`

### Requirement: herdr worker tabs (R3)

On herdr, worker tabs SHALL live in the home workspace and SHALL be labelled `<base><slaves_tab_suffix>-N`, where N ≥ 1 is the smallest unused number. Each worker tab SHALL hold at most `[multiplexer] panes_per_tab` worker panes.

#### Scenario: Tabs are numbered from one

- **WHEN** a herdr fleet whose home base is `Agentic` spawns its first worker
- **THEN** the worker lands in a tab labelled `Agentic-slaves-1` in the home workspace

### Requirement: herdr placement backfills before creating (R3a)

On herdr, a free slot in an existing worker tab SHALL be filled before any new tab is created, and a new tab SHALL be created only when every worker tab is full. The fleet's total number of workers SHALL still be bounded by `max_panes`, the usage throttle and the conductor's spawn budget.

#### Scenario: Two per tab with backfill

- **WHEN** a herdr fleet with `max_panes=5` and `panes_per_tab=2` has five ready beads
- **THEN** one tick creates `Agentic-slaves-1`, `Agentic-slaves-2` and `Agentic-slaves-3` holding 2, 2 and 1 workers
- **AND** after a run in `Agentic-slaves-1` is reaped, the next ready bead is spawned into `Agentic-slaves-1` without creating a tab
- **AND** `Agentic-slaves-4` is created only once every worker tab holds two workers

#### Scenario: The total cap still binds

- **WHEN** a herdr fleet has `max_panes=2` and a conductor spawn budget of 1
- **THEN** the first tick spawns exactly one worker, the second tick spawns the second worker into the same tab, and a third tick spawns nothing

### Requirement: A herdr worker tab lives exactly as long as its workers (R4)

A worker pane's life SHALL be its wrapper's life: the worker process replaces the pane's shell, so signalling the wrapper releases the pane. A legacy pane with no wrapper on record SHALL be closed by its id without moving focus. When the last worker pane in a herdr worker tab is gone, the tab SHALL be gone as well.

#### Scenario: Reaping the last worker closes its tab

- **WHEN** the only worker in `Agentic-slaves-2` is reaped
- **THEN** the next snapshot contains neither that pane nor `Agentic-slaves-2`, `Agentic-slaves-1` is untouched, and the tick report carries `pane-released`

#### Scenario: A legacy pane is closed by id

- **WHEN** an adopted worker pane with no recorded wrapper pid is released on herdr
- **THEN** the pane is closed by id, no focus call is made, and the pane's tab disappears if that pane was its last

### Requirement: Home anchor and domain hint (R5)

On herdr, the home pane's workspace label, with attention markers stripped, SHALL be the home-tab base from which the fleet's domain is derived when no domain is supplied. The fleet's attention markers SHALL decorate that workspace label. A scheduler started inside one of its own worker tabs SHALL be refused.

#### Scenario: The workspace label is the domain hint

- **WHEN** the scheduler is anchored in a herdr pane whose workspace is labelled `Agentic [BLOCKED]`
- **THEN** the tick reports home tab `Agentic` and domain `agentic`
- **AND** retitling renames the workspace, not the home tab

#### Scenario: Starting inside a worker tab is refused

- **WHEN** a herdr scheduler is started from a pane in `Agentic-slaves-1`
- **THEN** it refuses with the existing "running inside its own slaves tab" message

### Requirement: Headless herdr serve (R5a)

A headless `serve --domain X` on herdr SHALL use the workspace whose marker-stripped label matches the registration's tab base, ignoring case, and SHALL create that workspace when none exists. When several workspaces match, it SHALL use the one the scheduler journal proves this board created (the latest binding note for that label on this herdr endpoint, not revoked); when none of the matches is proven, it SHALL use the one with the lowest position. In both cases it SHALL report the anomaly once per tick.

#### Scenario: Headless serve finds or creates the workspace

- **WHEN** a headless tick for registration tab base `Rust` runs against a herdr session with no workspace labelled `Rust`
- **THEN** workspace `Rust` is created, `Rust-slaves-1` is created inside it, and the worker is spawned there
- **AND** when a workspace labelled `Rust [NEEDS INPUT]` already exists, it is used instead of creating a duplicate

#### Scenario: Duplicate workspace labels

- **WHEN** two workspaces are labelled `Rust` and the scheduler journal proves neither was created by this board
- **THEN** the one with the lowest position is used, and the tick reports one anomaly

#### Scenario: Duplicate workspace labels with one proven

- **WHEN** two workspaces are labelled `Rust`, and the scheduler journal proves this board created the higher-positioned one
- **THEN** the proven workspace is used for placement and adoption, not the lower-positioned one, and the tick reports one anomaly

### Requirement: Worker pane title and adoption (R6)

On every backend, a worker pane's title SHALL be the rendered title of the bead being worked on. A workflow's display-only rename SHALL be tolerated and overwritten on the next tick. On herdr, adoption SHALL read the pane's label only, never the terminal title the process emits, and SHALL consider only panes in the fleet's own worker tabs within the fleet's workspace. A headless serve SHALL NOT adopt in a workspace found by label alone unless the scheduler journal shows this board created it.

#### Scenario: Adoption is scoped to the fleet's worker tabs

- **WHEN** a pane labelled `build: tevel-abc12` with no live run sits in `Agentic-slaves-2` of the fleet's workspace
- **THEN** it is adopted
- **AND** a pane with the same label in a non-worker tab of that workspace, or in another workspace's `Agentic-slaves-1`, is not adopted

#### Scenario: A headless label-only workspace without proof is not adopted from

- **WHEN** a headless serve for registration tab base `Rust` finds workspace `Rust` by its label alone, the scheduler journal records no scheduler on this board creating that workspace, and a pane labelled `build: tevel-abc12` with no live run sits in its `Rust-slaves-1`
- **THEN** adoption is refused in that workspace: the pane is not adopted and no run is journalled for `tevel-abc12`
- **AND** the refusal is reported

### Requirement: herdr refuses control bytes in a worker launch (R6a)

On herdr the worker command is delivered as typed input to the tab's shell, so a spawn SHALL be refused, before any herdr command is issued, when any element of the worker argv or its working directory contains a C0 control byte, DEL, or a C1 control character. Nothing SHALL be stripped from the argv. The launch line SHALL be quoted so that POSIX shells and fish parse it identically.

#### Scenario: A bead title carrying a control byte does not spawn

- **WHEN** a ready bead's title contains Ctrl-U (`\x15`) and `[worker] command` substitutes `{title}`
- **THEN** the herdr spawn fails with a herdr error, no herdr command is issued for that pane, and no worker tab is created for it, even when every existing worker tab is full

### Requirement: Backend selection (R7)
The backend SHALL be chosen by `--multiplexer` when given, otherwise by `[multiplexer] backend`, otherwise by auto-detection: `herdr-core` when `HC_TERMINAL_ID` is set, else `herdr` when `HERDR_ENV` is set, else `zellij` when `ZELLIJ` is set, else `tmux` when `TMUX` is set, else `zellij`. `headless` is selected explicitly via flag or config.

#### Scenario: Precedence
- **WHEN** the flag is `herdr` and the config says `zellij`
- **THEN** herdr is used
- **AND** with no flag, config `auto`, and `HERDR_ENV` set, herdr is used; with none of `HC_TERMINAL_ID`, `HERDR_ENV`, `ZELLIJ`, or `TMUX` set, zellij is used

#### Scenario: Auto prefers herdr-core inside an hc terminal
- **WHEN** there is no flag, the config says `auto`, and both `HC_TERMINAL_ID` and `HERDR_ENV` are present
- **THEN** herdr-core is used
- **AND** `--multiplexer herdr` or `[multiplexer] backend = "herdr"` still selects herdr in the same environment

#### Scenario: Auto-detection selects tmux when TMUX is set
- **WHEN** no `--multiplexer` flag is set, `[multiplexer] backend` is `"auto"`, `TMUX` is set, and `HC_TERMINAL_ID`, `HERDR_ENV`, and `ZELLIJ` are unset
- **THEN** the `tmux` backend is selected

### Requirement: Journal tab_id (R8)

`run.spawned`, `run.revived` and `run.adopted` SHALL carry the backend's tab id: a JSON integer on zellij, unchanged from today, and a JSON string on herdr.

#### Scenario: Per-backend tab_id type

- **WHEN** a worker is spawned on herdr into tab `g1:t2`
- **THEN** `run.spawned` carries `"tab_id": "g1:t2"`
- **AND** a worker spawned on zellij into tab 3 carries `"tab_id": 3`

### Requirement: Workflow claim labels the hc terminal

When `bead_tracker.py claim --workflow <workflow>` runs inside an hc terminal (`HC_TERMINAL_ID` is set), it SHALL set that terminal's `task` label to `<workflow>: <bead>`. The label is display-only and best-effort: a failure to set it SHALL NOT change the claim's result or exit status. The claim's JSON result SHALL report the outcome of the hc label next to `pane_label` and `pane_label_detail`.

#### Scenario: Claim inside an hc terminal
- **WHEN** `bead_tracker.py claim --bead tevel-1 --workflow build` runs with `HC_TERMINAL_ID=t7` and the local claim lands
- **THEN** it runs `hc label t7 task=build: tevel-1` and reports the label in the JSON result

#### Scenario: hc label fails
- **WHEN** `hc label` exits non-zero or `hc` is not on `PATH`
- **THEN** the claim's result and exit status are the same as if the label had succeeded, and the failure detail is reported in the JSON result

#### Scenario: Outside an hc terminal or without a workflow
- **WHEN** `HC_TERMINAL_ID` is unset, or `claim` runs without `--workflow`
- **THEN** no hc command runs

### Requirement: Workflow claim hc label is independent of herdr

The hc executable SHALL be invoked as `hc` on `PATH` with an argument list and no shell, and the claim SHALL write no hc label key other than `task`. The hc label and the herdr pane rename (when `HERDR_PANE_ID` is set) SHALL be attempted independently, and the herdr rename SHALL behave exactly as before.

#### Scenario: Inside both herdr and hc
- **WHEN** both `HERDR_PANE_ID` and `HC_TERMINAL_ID` are set
- **THEN** the herdr pane is renamed exactly as before and the hc `task` label is set, each independently of the other's outcome

### Requirement: herdr-core worker terminals

On herdr-core, each worker SHALL be one hc terminal, started with no parent terminal and with notes disabled so that it outlives the scheduler's terminal and types nothing into any terminal. Each worker terminal SHALL carry a `lotan.fleet` label naming its fleet and a `lotan.bead` label identifying its bead. Each worker terminal SHALL have a unique hc name of at most 32 characters, and the worker's command SHALL be run directly, never typed into a shell.

#### Scenario: A worker is spawned

- **WHEN** the scheduler spawns a worker for bead B in fleet F on herdr-core
- **THEN** an hc terminal exists that has no parent, carries `lotan.fleet=F` and a `lotan.bead` label whose value names B, and no note was typed into any terminal

### Requirement: herdr-core worker titles survive a scheduler restart

The `lotan.bead` value SHALL be the worker pane's title exactly as the scheduler gave it when spawning or retitling the worker, and the pane title SHALL be read back from that label after a scheduler restart.

#### Scenario: The scheduler restarts

- **WHEN** the scheduler restarts against the same hc core
- **THEN** the worker's pane title and its tab name are read back from hc labels alone

### Requirement: herdr-core herdr-app layout

Each worker terminal SHALL carry a `herdr.tab` label identifying its worker tab and, when the home terminal carries a `herdr.space` label, the same `herdr.space` value. lotan SHALL NOT write herdr-app's layout document.

#### Scenario: Home terminal in a herdr-app space

- **WHEN** the home terminal carries `herdr.space=S`
- **THEN** every worker terminal the scheduler spawns carries `herdr.space=S`

### Requirement: herdr-core worker tab naming and lifetime

When a herdr-app window runs on the scheduler host, the worker tab SHALL be named `<base><slaves_tab_suffix>-N` in that window; when no such window is reachable, naming SHALL be skipped silently and SHALL NOT fail the spawn. A worker tab SHALL exist from its creation by the scheduler until its last worker terminal is released, and SHALL disappear with that terminal.

#### Scenario: No herdr-app window on the host

- **WHEN** a worker is spawned and `herdr-app` reports no window or is not installed
- **THEN** the spawn succeeds, the worker terminal carries its `herdr.tab` label and no error is reported

### Requirement: herdr-core fleet identity

On herdr-core, the fleet name SHALL come from the `lotan.fleet` label on the home terminal, and attention markers SHALL be written to the `lotan.attention` label on the home terminal. A home terminal with no `lotan.fleet` label SHALL have no fleet name, and renaming the fleet SHALL write the name without markers to `lotan.fleet` and the markers to `lotan.attention`.

#### Scenario: Operator names the fleet

- **WHEN** the operator runs `hc label <home terminal> lotan.fleet=alpha`
- **THEN** the scheduler's fleet name is `alpha`

#### Scenario: Attention markers

- **WHEN** the scheduler marks the fleet as needing attention
- **THEN** the markers are written to the home terminal's `lotan.attention` label and `lotan.fleet` keeps the bare name

### Requirement: herdr-core release, adoption and server identity

On herdr-core, release SHALL use `hc kill` and `hc rm`: a released worker's hc terminal SHALL no longer exist. Adoption SHALL consider only terminals that carry the fleet's `lotan.fleet` label and a `lotan.bead` label. The server instance SHALL be read from `hc server status`. The server instance SHALL change when the hc core process restarts.

#### Scenario: A worker is released

- **WHEN** the scheduler releases a worker
- **THEN** its hc terminal no longer exists and, when it was the last worker of its tab, that tab is gone

#### Scenario: A foreign terminal is not adopted

- **WHEN** an hc terminal carries `lotan.fleet=F` but no `lotan.bead` label
- **THEN** the scheduler for fleet F does not adopt it

### Requirement: herdr-core finished and gone terminals

A worker terminal that has finished SHALL NOT count as a live worker, and reading the screen of a terminal that no longer exists SHALL yield empty text and no error.

#### Scenario: A worker's program exits

- **WHEN** a worker terminal's program has exited and the terminal is finished
- **THEN** the next snapshot does not count it as a live worker, and reading its screen after it is removed yields empty text and no error

### Requirement: herdr-core journal tab_id

On herdr-core, `run.spawned`, `run.revived` and `run.adopted` SHALL carry the tab id as a JSON string.

#### Scenario: A worker is spawned on herdr-core

- **WHEN** `run.spawned` is journalled for a worker on herdr-core
- **THEN** its `tab_id` is a JSON string

### Requirement: herdr-core worker tabs

On herdr-core, the scheduler SHALL place workers in worker tabs named `<base><slaves_tab_suffix>-N`, where N is the smallest unused number starting at 1; each worker tab SHALL hold at most `[multiplexer] panes_per_tab` workers, a free slot in an existing worker tab SHALL be filled before a new tab is created, and the fleet's total number of workers SHALL still be bounded by `max_panes`.

#### Scenario: Two per tab with backfill on herdr-core

- **WHEN** a herdr-core fleet whose home base is `Agentic` has `max_panes=5`, `panes_per_tab=2` and five ready beads
- **THEN** one tick creates `Agentic-slaves-1`, `Agentic-slaves-2` and `Agentic-slaves-3` holding 2, 2 and 1 workers
- **AND** after a run in `Agentic-slaves-1` is reaped, the next ready bead is spawned into `Agentic-slaves-1` without creating a tab

#### Scenario: The last worker closes its tab

- **WHEN** the last worker of a herdr-core worker tab is reaped
- **THEN** that worker tab no longer exists

### Requirement: Native macOS limits/pressure and `tmux` / `headless` multiplexers
On `darwin/arm64`, `internal/limits` SHALL apply niceness via direct `unix.Getpriority`/`Setpriority` (dropping CPU affinity cleanly), and `internal/pressure` SHALL read Darwin `sysctl`/VM stats and memory pressure into `Snapshot`. `internal/tmux` and `internal/headless` SHALL implement `multiplexer.Client`, with `headless` tracking detached subprocesses in `<stateDir>/headless/panes.json` (`0600`) and rolling logs.

#### Scenario: Headless backend runs full tick lifecycle without a terminal multiplexer
- **WHEN** `[multiplexer] backend = "headless"` runs in an environment with neither `ZELLIJ`, `HERDR_ENV`, `HC_TERMINAL_ID`, nor `TMUX`
- **THEN** `RequireInside` succeeds, `NewPane` spawns a tracked detached worker process with rolling log capture for `DumpScreen`, and `ClosePane` terminates it cleanly

### Requirement: Multiplexer labels, worktree sweep namespaces, and OS runtime wrappers
Runtime identifiers SHALL be `hc` labels `lotan.{fleet,bead,attention,tab_name,tab_seq,close_on_exit}`, `tmux` options `@lotan_{title,fresh}`, worktree sweep `refs/lotan/reaped/` / `.lotan-sweep-` / `lotan-worktree-sweep-commented`, systemd scope `lotan-worker-*`, desktop notifications `"lotan: "` / `--app-name=lotan`, and Seatbelt `lotan-sandbox-*.sb`, with no legacy `shachar`/`tevel` fallbacks.

#### Scenario: Workers are labelled `lotan.*`
- **WHEN** the scheduler spawns a worker in a herdr home terminal labelled `lotan.fleet=main`
- **THEN** it labels the worker pane with `lotan.bead` and `lotan.fleet`, and a `shachar.fleet` label is not read

### Requirement: Interactive supervisor pane launch and close on `herdr-core`
`herdrcore.CLI` SHALL provide `LaunchSupervisor(supervisorID, name, argv, cwd)` spawning an interactive background terminal labelled `lotan.supervisor=<id>` and `task=<name>`, `SupervisorLive(paneID)` probing whether a terminal is currently live, and `CloseSupervisor(paneID)` closing terminals carrying a non-empty `lotan.supervisor` label while refusing unlabelled foreign terminals. `ClosePane` SHALL remain restricted to fleet worker terminals carrying both `lotan.fleet` and `lotan.bead`.

#### Scenario: `herdr-core` launches and closes a supervisor terminal without touching foreign terminals
- **WHEN** `LaunchSupervisor("sup-1", "lotan-supervisor", ["pi", "/skill:lotan-supervisor"], "/home/u")` runs
- **THEN** `hc run` creates a terminal labelled `lotan.supervisor=sup-1` and `task=lotan-supervisor`
- **AND** `CloseSupervisor` kills and removes that terminal while refusing any terminal lacking `lotan.supervisor`
- **AND** `ClosePane` continues to refuse terminals that carry `lotan.supervisor` without `lotan.fleet` and `lotan.bead`

### Requirement: Conductor-side local multiplexer screen hashing for `PaneDigest`
A `lotan loop` conductor answering `Request.pane_digest` SHALL, for each active non-lost run with a non-empty `pane_id`, first hash `state_digest` from `<StateRunDir>/worker-heartbeat.json` (when readable, matching `SpawnToken`, and non-empty) without calling `DumpScreen`. Otherwise, it SHALL fall back to `DumpScreen` on `herdr-core`, `tmux`, or `zellij`, discarding raw text immediately, and return an empty `sha256` only when neither source is available.

#### Scenario: Conductor hashes ACP heartbeat `state_digest` first without calling `DumpScreen`
- **WHEN** a conductor receives `Request.pane_digest` for an active run whose `worker-heartbeat.json` matches its `SpawnToken` and has a non-empty `state_digest` (including on a `headless` multiplexer)
- **THEN** it returns `sha256` equal to the lowercase hex SHA-256 of `state_digest`, does not invoke `DumpScreen`, and returns only `run_id`, `pane_id`, `sha256`, and `pending_question`

#### Scenario: Conductor hashes local multiplexer pane screen without exporting raw bytes
- **WHEN** a conductor receives `Request.pane_digest` for an active run without a matching non-empty `state_digest`
- **THEN** it reads the pane via `DumpScreen` on `herdr-core`, `tmux`, or `zellij` (discarding raw text after hashing), returns only `run_id`, `pane_id`, `sha256`, and `pending_question`, and returns an empty `sha256` only if the pane is lost/gone or the backend is `headless` with no matching ACP heartbeat
