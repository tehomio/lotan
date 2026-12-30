# lotan/cli/drains Specification

## Purpose
Drain, fleet, pause, tick-report, worker-claim, and daemon/service lifecycle CLI commands: `drain`, `pause`, `attach`, `service`, `up`/`down`, `import`, `loop --hub-mode`, and deploy authorization.

## Requirements
### Requirement: attach accepts --max-priority

`lotan attach` SHALL accept `--max-priority N`, N an integer from 0 to 4, as the attached fleet's own priority cutoff. `serve` and `loop` SHALL NOT accept the flag. A value outside 0 to 4 SHALL exit 2 before any registration is written or any conductor runs.

#### Scenario: The flag is accepted on attach

- **WHEN** `lotan attach --domain infra --max-priority 0` runs
- **THEN** the infra registration it hands the conductor carries `max_priority` 0

#### Scenario: Out of range is refused at startup

- **WHEN** `lotan attach --domain infra --max-priority 5` runs
- **THEN** it exits 2 with stderr containing `--max-priority must be an integer 0-4, got 5`, and no registration is written

#### Scenario: A non-integer is refused at startup

- **WHEN** `lotan attach --domain infra --max-priority x` runs
- **THEN** it exits 2 with the flag parser's invalid-argument message naming `--max-priority`

#### Scenario: serve has no such flag

- **WHEN** `lotan serve --domain infra --max-priority 0` runs
- **THEN** it exits 2 with stderr containing `unrecognized arguments: --max-priority`

### Requirement: status lists fleets with their effective cutoff

After contract, status shows the one fleet of the repository with its effective cutoff, and `lotan --json status` SHALL carry a single `fleet` object and a `drains` list in place of the fleets list and focus keys. Fields this change adds to status, the tick report and the board say drain.

#### Scenario: A fleet with its own cutoff

- **WHEN** the fleet's registration stores `max_priority` 0 and `[selection] max_priority` is 4
- **THEN** `lotan status` shows the one fleet with cutoff `p0 (attach)` and no other fleet line
- **AND** `lotan --json status` carries one `fleet` object with `max_priority` 0 and `effective_max_priority` 0, a `drains` list, and no `fleets`, `focus` or `focuses` key

#### Scenario: An empty registry

- **WHEN** no registration exists
- **THEN** the text form shows no registered fleet, and the JSON form carries `"fleet": null` and a `drains` list (`[]` when no drain is active) and no `fleets` key

### Requirement: Tick report lists drains

The tick report SHALL list every drain entry as `<epic|bead> <id>: <unfinished> unfinished, <n> workable now, <active> active`, with the ceiling suffix and pulled-in beads of an epic drain, and SHALL state that only drained work is admitted and that `lotan drain remove <id>` ends one. Beads withheld by `no-auto` under an epic drain are listed with `lotan drain allow <id>` as the way to release one.

#### Scenario: Two drains in JSON

- **WHEN** A and B are active and `tick --json` runs
- **THEN** the document has `focuses` of length two and no `focus` key

#### Scenario: No drain

- **WHEN** no drain is active and `tick --json` runs
- **THEN** `focuses` is `[]`

#### Scenario: A withheld bead names drain allow

- **WHEN** epic E is an active drain, bead B under it is labelled `no-auto`, and `tick` runs
- **THEN** the report lists E as `epic E: ...`, says only drained work is admitted, and lists B with `lotan drain allow B`, never `focus --allow` or a label edit

### Requirement: `pause` pauses every fleet

`lotan pause [--note TEXT]` SHALL pause the repository's one fleet: no new run is admitted until the pause is lifted. Pause is fleet-wide only; `pause --domain` no longer exists.

#### Scenario: Pause everything

- **WHEN** nothing is paused and `lotan pause` is run
- **THEN** it journals `pause.set` with no `domain` key and prints `paused every fleet: no new work will be admitted; runs in flight keep draining and lost runs are still revived`

#### Scenario: Idempotent

- **WHEN** every fleet is already paused and `lotan pause` is run
- **THEN** it writes nothing, prints `already paused every fleet` with who set it and when, and exits 0

#### Scenario: A domain-scoped pause is refused

- **WHEN** `lotan pause --domain infra` is run
- **THEN** it exits with the usage code naming the unknown flag and writes nothing

### Requirement: Bare `pause --clear` lifts every pause

`pause --clear` lifts every pause, the fleet-wide pause and any domain-scoped pause recorded by an earlier binary, recording one clear event per scope. `pause --status` SHALL list such a leftover scoped pause as `legacy scoped pause <scope> (cleared by pause --clear)`.

#### Scenario: Clear everything

- **WHEN** the fleet-wide pause is set and a domain-scoped pause for `infra` recorded by an earlier binary is also present, and `lotan pause --clear` is run
- **THEN** it journals one `pause.cleared` per scope (one with no `domain` key and one for `infra`) and no pause remains

#### Scenario: A leftover scoped pause is listed

- **WHEN** a domain-scoped pause for `infra` recorded by an earlier binary is present and `lotan pause --status` is run
- **THEN** it lists `legacy scoped pause infra (cleared by pause --clear)`

### Requirement: `pause --status` shows pauses read-only

`lotan pause --status [--domain D]` SHALL write nothing and list every active pause, or with `--domain` the pauses in effect for D, each with scope, actor, time, note and how many runs in its scope hold a pane; with none it SHALL print `no pause is set — every fleet admits new work`. Under `--json` it SHALL print a list of `{scope, domain, set_by, set_at, note, active}`, `[]` when none. `--status` with `--clear` or `--note` SHALL exit 2.

#### Scenario: Status lists a domain pause

- **WHEN** infra is paused and `lotan --json pause --status` is run
- **THEN** it prints a one-element list whose entry has `scope` `domain` and `domain` `infra`, and writes nothing

#### Scenario: Status with nothing paused

- **WHEN** nothing is paused and `lotan --json pause --status` is run
- **THEN** it prints `[]`

### Requirement: The tick report carries the fleet's pauses

The tick report document SHALL carry `pauses` directly after `focuses`: a list, empty when the fleet is not paused, of one object per pause in effect for that fleet, in journal order, with `scope` (`global` or `domain`), `domain`, `set_by`, `set_at` and `note`. The text report SHALL print one PAUSED line per such pause before the FOCUS lines and one trailer saying how many runs are in flight or that the fleet is drained.

#### Scenario: Paused tick JSON

- **WHEN** a pause on every fleet is active and `tick --json` runs
- **THEN** `pauses` has one entry with `scope` `global`, and `focuses` is still present

#### Scenario: Not paused

- **WHEN** no pause is active
- **THEN** `tick --json` carries `"pauses": []`

### Requirement: `status` shows every pause

`status` SHALL print one PAUSED block per active pause before the FOCUS blocks, reading `PAUSED, DRAINED` when no run in that pause's scope holds a pane. `status --json` SHALL always carry a `pauses` list.

#### Scenario: Drained

- **WHEN** every fleet is paused and no run holds a pane
- **THEN** `status` shows `PAUSED, DRAINED — every fleet: no new work is admitted; no run holds a pane`

#### Scenario: Status JSON when nothing is paused

- **WHEN** no pause is active
- **THEN** `status --json` carries `"pauses": []`

### Requirement: The tick report shows each drain's ceiling

Each object of the tick report document's `focuses` list SHALL carry `max_priority` (integer, or null with no ceiling), `above_ceiling` (integer, 0 with no ceiling) and `pulled_in` (a list of `{id, title, priority, rank}` for the drain's blockers pulled in from outside its epic, `[]` when none). For a ceiling drain, `unfinished` SHALL count within-ceiling plus pulled-in beads.

#### Scenario: A ceiling drain in tick JSON

- **WHEN** drain E has ceiling 2, three beads above the ceiling, and one outside P4 blocker X pulled in at rank 2
- **THEN** its `focuses` object carries `max_priority: 2`, `above_ceiling: 3` and `pulled_in: [{id: X, title, priority: 4, rank: 2}]`

#### Scenario: A ceiling-less drain in tick JSON

- **WHEN** drain E has no ceiling
- **THEN** its `focuses` object carries `max_priority: null`, `above_ceiling: 0` and `pulled_in: []`

### Requirement: The text reports show each drain's ceiling

The tick text FOCUS line of a ceiling drain SHALL add `ceiling P<N>, <k> above it left untouched` and one `pulled in from outside` line per outside blocker; a drain without a ceiling SHALL print exactly today's line. The `status` FOCUS block of a ceiling drain SHALL add a ceiling line read from the folded board, with no tracker read and no new `status --json` field. Bare `focus --json` SHALL carry `max_priority` per drain.

#### Scenario: Status shows the ceiling

- **WHEN** drain E has ceiling 2 and `status` is run
- **THEN** E's FOCUS block carries a ceiling line naming P2, and `status --json` carries no new field

#### Scenario: A ceiling-less drain prints today's line

- **WHEN** drain E has no ceiling and a tick runs
- **THEN** its FOCUS line is byte-identical to the line printed before this change

### Requirement: Tick report lists human-gated parks

The tick report SHALL list every currently parked human-gated run whose park episode has not been alerted in the home pane, with its run, bead, blockers and action in the rendered text, and additionally its gate kind and `parked_at` under key `human_gated` in `status --json` and `tick --json` (an empty array when there are none). On the tick a run newly parks human-gated, the fleet SHALL emit one batched notice line naming the new runs and their actions, also logged at WARN, whether or not the fleet has a home pane and whether or not `[compact]` is enabled.

#### Scenario: A deferred alert stays listed

- **WHEN** a run parks human-gated and its home-pane alert is deferred because the pane is busy
- **THEN** `human_gated` lists it on that tick and on every later tick until `run.human_alerted` is journaled for that episode

#### Scenario: The WARN line on a headless fleet

- **WHEN** a headless fleet parks a run on a `needs-spec` blocker
- **THEN** that tick emits one WARN-logged notice line naming the run and "request Research", and later ticks emit none for it

#### Scenario: No human-gated parks

- **WHEN** no parked run is human-gated
- **THEN** `human_gated` is an empty array and no notice line is emitted

### Requirement: `drain` manages the drain list
The CLI SHALL provide the `lotan drain` family for both drain-list management (`add`, `remove`, `list`, `status`, `allow`) and detached drain-daemon control (`start`, `stop`, `restart`, `logs`). Existing drain-list admission and inspection semantics for `add`, `remove`, `list`, `status`, and `allow` remain unchanged.

#### Scenario: a loose bead joins a working loop
- **GIVEN** mode is drains and bead B has no active drain ancestor
- **WHEN** the operator runs `lotan drain add B`
- **THEN** B becomes a one-bead drain ranked by its own priority

#### Scenario: a bead under an active drain is refused
- **GIVEN** epic E is an active drain and bead B is its descendant
- **WHEN** the operator runs `lotan drain add B`
- **THEN** the command exits non-zero naming E and the drain list is unchanged

#### Scenario: Existing drain admission verbs continue unchanged alongside daemon verbs
- **WHEN** the operator runs `lotan drain add <id>`, `lotan drain list`, or `lotan drain status --json`
- **THEN** admission, listing, and `lotan.drain.status/v1` measurement behave identically to prior releases

### Requirement: `drain allow` releases a `no-auto` bead inside an epic drain

`lotan drain allow <bead> [<bead>...] [--note TEXT]` SHALL release each named `no-auto` bead for unattended work under the active epic drain that contains it, in both `[selection] mode` values from the expand release on; it replaces `focus --allow` and its arguments, refusals and journal effect are those of today's `focus --allow`. Arguments: one or more bead ids and an optional note; no other flag is accepted (`--max-priority` and `--clear` are usage errors) and no bead id is a usage error. Each bead resolves to exactly one drain: the active epic drain whose subtree contains it, or else the one drain whose ceiling pulls it in. Refusals, each exiting non-zero and journalling nothing: no epic drain is active; a bead is inside no active drain; a bead is pulled in by more than one drain; the tracker listing fails. Journal effect: one `focus.bead_allowed` event per bead naming the bead, the owning drain epic, the actor and the note, written in argument order after every bead resolved; the allowance ends when that drain ends. A journal write that fails partway reports the beads already journalled and those not journalled, and exits non-zero. It is the only release of a `no-auto` hold inside a drain; every report and hint that names such a release names `lotan drain allow <id>`, never a label edit by hand.

#### Scenario: a held bead is released
- **GIVEN** epic E is an active drain and bead B under it is labelled no-auto
- **WHEN** the operator runs `lotan drain allow B`
- **THEN** one focus.bead_allowed event names B and E and B becomes admissible under E

#### Scenario: a bead outside every drain is refused
- **GIVEN** epic E is an active drain and bead C is not in its subtree nor pulled in
- **WHEN** the operator runs `lotan drain allow C`
- **THEN** the command exits non-zero naming E and writes no journal event

### Requirement: `drain status` is the CLI-owned drain measurement

`lotan drain status [<id>]` SHALL measure active drains in rank order and emit fixed-format text plus `--json` under schema `lotan.drain.status/v1`, including optional `closeout` (omitted when absent) alongside all existing fields. When an entry has an active `closeout`, `done` SHALL be `false`, text output SHALL omit `, done`, and text output SHALL print a `closeout:` line naming stage and PR/release URLs. No skill, formula, or script recomputes these fields.

#### Scenario: JSON is stable

- **WHEN** `lotan drain status --json` runs twice with two active drains and no tracker or journal change
- **THEN** both outputs are byte-identical and carry schema `lotan.drain.status/v1`

#### Scenario: Epic in closeout is not marked done

- **WHEN** epic drain E has 10/10 child beads closed and `Board.EpicCloseouts["E"]` is in stage `awaiting-release` with PR `#45` and release run URL
- **THEN** `lotan drain status --json` emits `done: false` and `closeout.stage: "awaiting-release"` with PR and release run URLs, and text output omits `, done` and prints a `closeout:` line naming stage and URLs

### Requirement: `lotan focus` is removed

Through the migrate phase `lotan focus` SHALL behave as before and, in drains mode, SHALL print a deprecation notice naming `lotan drain`. After contract `lotan focus` is removed: `lotan focus` with any arguments SHALL exit with the usage code and a message naming `lotan drain`, and it SHALL change nothing.

#### Scenario: focus after contract
- **WHEN** the operator runs `lotan focus E` on a contract-phase binary
- **THEN** it exits 2, names `lotan drain` and writes no journal event

### Requirement: No command accepts `--domain`

After contract, No command accepts `--domain`: serve, attach, loop, tick, pause, adopt, worker, release and config SHALL refuse it as an unknown flag, and every command SHALL act on the one fleet of the repository, whose identity comes from the configuration's single-fleet resolution. Registration state written by an earlier binary is honoured when its name matches the resolved fleet and is otherwise cleared as stale with one warning line, so the conductor serves exactly one fleet.

#### Scenario: a leftover second registration
- **GIVEN** an earlier binary registered fleets `lotan` and `rust`
- **WHEN** a contract-phase loop starts with resolved fleet `lotan`
- **THEN** `rust` is cleared as stale with a warning and only `lotan` is served

### Requirement: Tick report lists epic closes

The tick report SHALL carry `epic-closed` actions in close order, `epic-integration` when an integration PR is open or awaiting merge, and `epic-closeout` when held in release confirmation or `release-failed`. Each `focuses` entry in `tick --json` (and `reports.jsonl`) SHALL carry `closeout` when active. Failed closes SHALL appear in `errors` with their consecutive-failure count.

#### Scenario: A tick closes two epics

- **WHEN** a tick closes sub-epic S and then epic E
- **THEN** its actions include `epic-closed` for S followed by `epic-closed` for E

#### Scenario: A tick holding an epic in release confirmation reports closeout state

- **WHEN** drain E is in `awaiting-release` on a tick
- **THEN** the tick report includes an `epic-closeout` action for E and E's `focuses` entry carries its `closeout` object

#### Scenario: A failed close is an error

- **WHEN** closing epic E fails for the first time
- **THEN** the report's errors name E with `(1/3 consecutive)` and no `epic-closed` action names E

### Requirement: External issue tracker import (`lotan import`) and `external_ref` propagation
`lotan` SHALL provide `lotan import github` (built-in GitHub/GHES issue import via `gh`) and `lotan import external <REF>` (pluggable local-only `[tracker.external] fetch_command`), creating or updating deduplicated beads carrying `external_ref` and emitting `lotan.import/v1` JSON when `--json` is passed. Claimed runs SHALL propagate `external_ref` into `run.claimed`, `worktree` `{external_ref}`/`{external_slug}` templates, `LOTAN_EXTERNAL_REF`, and PR title templates.

#### Scenario: Repeated GitHub issue import is idempotent by `external_ref`
- **WHEN** `lotan import github --issue 42 --json` runs twice against the same repository
- **THEN** the first run creates one bead with `external_ref = "gh-42"` and the second run updates or reports it as existing without creating a duplicate bead

#### Scenario: External CLI adapter imports a Jira ticket
- **WHEN** `[tracker.external]` configures `adapter = "command"` and `fetch_command` returning valid ticket JSON for `PROJ-123`, and an operator runs `lotan import external PROJ-123`
- **THEN** `lotan` creates a bead with `external_ref = "PROJ-123"` and spawns worktrees/branches using `{external_ref}` when configured

### Requirement: Worker CLI confinement resilience
Worker-invoked CLI subcommands (`report`, `pr`, `done`, `blocked`, `exhausted`, `ask`, `molecule`) SHALL succeed when `~/.lotan/config.toml`, `~/.lotan/overlay/config.toml`, `~/.lotan/overlay/repos/<key>/config.toml`, and `~/.lotan/repos/<key>/config.toml` are absent or unreadable and `$LOTAN_SCHEDULER_REPO` + `$LOTAN_SCHEDULER_STATE_DIR` are supplied. `lotan molecule` SHALL read ignored beads from the `_scheduler` journal directly without enumerating sibling run directories under `<StateDir>/runs/`.

#### Scenario: Worker CLI subcommands succeed inside a confined sandbox
- **WHEN** `lotan report`, `lotan pr`, `lotan done`, `lotan ask`, or `lotan molecule` runs with `$LOTAN_SCHEDULER_REPO`, `$LOTAN_SCHEDULER_STATE_DIR`, and `$LOTAN_RUN` set while `~/.lotan/config.toml` and sibling run directories under `<StateDir>/runs/` are unreadable
- **THEN** each command records its journal event cleanly and exits `0`

### Requirement: `drain add --if-absent` enrolls safely and idempotently

`lotan drain add` SHALL accept `--if-absent` without changing non-`--if-absent` behavior. On an epic, `--if-absent` SHALL exit 0 as a no-op if already drained (preserving ceilings, notes, and allowances) or beneath an active parent drain, and SHALL exit 0 with a stderr warning without writing on contained-drain overlap or zero unfinished non-epic descendants. `--json` with `--if-absent` SHALL include `skipped: true` and `skip_reason` on skips and omit both otherwise.

#### Scenario: `--if-absent` preserves an active epic drain and its ceiling
- **WHEN** epic E is already an active drain with ceiling P2 and allowances, and `lotan drain add --if-absent E --note "research:demo"` runs
- **THEN** the command exits 0, journals no `focus.set` event, and E keeps ceiling P2, its original note, and its allowances

#### Scenario: `--if-absent` skips an epic beneath an active parent drain
- **WHEN** epic P is an active drain and `lotan drain add --if-absent C` runs for descendant epic C
- **THEN** the command exits 0, journals nothing, and reports C is already covered by P

#### Scenario: `--if-absent` warns and skips on contained drain or zero unfinished children
- **WHEN** `lotan drain add --if-absent E` runs for an epic E that contains an active sub-epic drain or has zero unfinished non-epic descendants
- **THEN** the command exits 0, journals nothing, and prints a warning to stderr naming the reason

#### Scenario: `--if-absent` skips an already-covered one-bead drain
- **WHEN** bead B is already a one-bead drain or sits beneath an active epic drain and `lotan drain add --if-absent B` runs
- **THEN** the command exits 0, journals nothing, and preserves other refusals such as closed status or `--max-priority`

#### Scenario: `--if-absent --json` reports skip metadata without altering plain `--json`
- **WHEN** `lotan --json drain add --if-absent E` skips an already-drained epic E
- **THEN** stdout is JSON with `"skipped": true` and `"skip_reason": "already-drained"`
- **AND** `lotan --json drain add F` without `--if-absent` omits `skipped` and `skip_reason`

### Requirement: Detached drain daemon control (`lotan drain start|stop|restart|logs`)
`lotan drain` SHALL provide `start`, `stop`, `restart`, and `logs` accepting an optional positional `<target>` (or `--all`; simultaneous `--repo` and positional `<target>`, or `--all` with a target, SHALL exit `2`). By default `start` SHALL launch a detached `setsid` `lotan --repo <root> serve` daemon logging to `<stateDir>/drain.log` (`0600`), verifying `loop.lock` acquisition idempotently, and `stop` SHALL terminate it via `SIGTERM` until `loop.lock` releases.

#### Scenario: Positional target starts and stops a detached drain daemon
- **WHEN** the operator runs `lotan drain start lot` from outside the repository without an installed OS service
- **THEN** a detached `setsid` `lotan --repo /work/acme/lotan serve` process acquires `<stateDir>/loop.lock`, logs to `~/.lotan/repos/<key>/state/drain.log`, and `lotan drain start lot` exits `0`
- **AND** a subsequent `lotan drain start lot` exits `0` reporting `already_running` without spawning a second process
- **AND** `lotan drain stop lot` stops the process, waits for `loop.lock` release, and exits `0`

#### Scenario: `drain start --all` selects boot-eligible repositories
- **WHEN** repo A has an active drain entry, repo B has no active drains and `autostart: true`, and repo C has no active drains and `autostart: false`
- **THEN** `lotan drain start --all` starts drain daemons for A and B and does not start C

### Requirement: Native OS service management (`lotan service install|uninstall|status`)
`lotan service` SHALL provide `install`, `uninstall`, and `status`, managing Linux `systemd --user` template `lotan-drain@.service` (`KillMode=process`, `Restart=on-failure`) and macOS LaunchAgents (`AbandonProcessGroup=true`, `KeepAlive.SuccessfulExit=false`). When a repo's unit is installed and reachable, `drain start|stop|restart` SHALL delegate to the OS service manager; otherwise they SHALL fall back to direct `setsid` daemons.

#### Scenario: Installing a Linux systemd user service enables the repo instance
- **WHEN** `lotan service install lot` runs on Linux with `systemd --user` available
- **THEN** `~/.config/systemd/user/lotan-drain@.service` (carrying `KillMode=process`) and `~/.lotan/repos/<key>/service.env` (`0600`) are written, `systemctl --user daemon-reload` and `systemctl --user enable --now lotan-drain@<key>.service` run, and the command exits `0`

### Requirement: Combined startup and shutdown (`lotan up` / `lotan down`)
`lotan up [<targets...> | --all] [--no-supervisor] [--json]` SHALL ensure the singleton interactive supervisor pane is running (unless `--no-supervisor`) and start drain daemons for the specified targets, cwd repository, or `--all` boot-eligible repositories (`lotan.up/v1`). `lotan down [<targets...> | --all] [--supervisor] [--force] [--json]` SHALL stop targeted drain daemons and stop the supervisor pane(s) when `--supervisor` or `--all` is passed (`lotan.down/v1`).

#### Scenario: `lotan up` and `lotan down` orchestrate supervisor and drains together
- **WHEN** the operator runs `lotan up --all`
- **THEN** the supervisor pane is ensured live and every boot-eligible repository's drain daemon is started
- **AND** running `lotan down` stops the targeted drain daemon(s) while leaving the supervisor running
- **AND** running `lotan down --all` stops all running drain daemons and the supervisor pane

### Requirement: Tick report carries the supervisor skill fingerprint
`TickReportDocument` (emitted by `lotan tick --json` and nested under `report` in `reports.jsonl`) SHALL carry `prompts_supervisor_skill` directly after `prompts_supervisor`, holding the current SHA-256 supervisor skill fingerprint (empty string when no supervisor skill files exist).

#### Scenario: Tick JSON includes `prompts_supervisor_skill`
- **WHEN** `lotan tick --json` runs in a repository whose core root contains `.lotan/skills/lotan-supervisor.md`
- **THEN** the JSON document carries `prompts_supervisor_skill` directly after `prompts_supervisor` with a 64-character lowercase hex digest

### Requirement: Worker-mode `lotan loop --hub-mode` and `lotan drain` hub proxy

`lotan loop` SHALL accept `--hub-mode standalone|worker`, failing fast if `worker` mode lacks `[server] enabled = true` or a `server`-shape tracker. Under `[server] mode = "worker"`, `lotan drain` SHALL proxy to the hub drain API: `drain status` text output SHALL keep its 1-line summary and append scrubbed indented detail lines (`closeout:`, `blocked:`, `needs-human:`, `no-auto:`, `post-merge:`, `wedged:`) when present; `--json` SHALL emit `HubDrainList` protojson.

#### Scenario: Worker-mode `lotan loop` refuses local-only tracker or disabled server

- **WHEN** an operator runs `lotan loop --hub-mode worker` in a repository with `[server] enabled = false` or `[tracker] shape = "local"`
- **THEN** `lotan loop` exits non-zero before starting any tick with a clear diagnostic message

#### Scenario: Worker-mode `lotan drain status` prints closeout, post-merge, and wedged detail lines under the summary line

- **WHEN** an operator runs `lotan drain status` in a worker-mode repository whose Hub epic drain carries `closeout.stage == "post-merge"` and `postMerge` beads, or is `wedged: true` with `wedgedReason` and `blocked`/`needsHuman`/`noAuto` beads
- **THEN** text output prints the 1-line progress summary (`<id> [<kind>] <closed>/<total> closed, <workable> workable, <blocked> blocked, <needs-human> need a person`) followed by two-space indented `closeout:` (via `drainstatus.Closeout.Line()`, even when `progress` is nil), `blocked:`, `needs-human:`, `no-auto:`, `post-merge:`, and `wedged:` lines as present, and `--json` emits `HubDrainList` protojson with `progress.postMerge`, `progress.wedged`, `progress.wedgedReason`, and `closeout`

### Requirement: `drain status` reports `post_merge` children, `post-merge` closeout stage, and `wedged` epic drains

`lotan drain status` (`lotan.drain.status/v1` JSON and text) SHALL surface `closeout.stage == "post-merge"` with `done: false`, additive `post_merge` (omitted when empty), and `wedged: true` plus `wedged_reason` (both omitted when false) on any non-done epic drain with zero non-withheld workable beads, zero `in_progress` scope beads, and no actively progressing closeout (`nil`, `release-failed`, or `post-merge`).

#### Scenario: Wedged epic drain reports `wedged: true` and `wedged_reason`

- **WHEN** an active epic drain `E` has `11/15` closed, `0` non-withheld workable beads, `0` `in_progress`, no active integration closeout in flight, and remaining beads held in `blocked` / `needs-human`
- **THEN** `lotan drain status --json` sets `wedged: true` and a concise `wedged_reason` naming the held beads, and text output prints a `wedged:` line

#### Scenario: Actively progressing or closed epic drain omits wedged fields

- **WHEN** an active epic drain has at least one non-withheld workable or `in_progress` bead, or an active `pr-open` / `awaiting-release` closeout
- **THEN** `lotan drain status --json` omits `wedged` and `wedged_reason`

### Requirement: The tracker commit follows the user-level tracker identity and the bd metadata database

`lotan tracker commit` and the interval commit SHALL read the identity through the shared reader (lotan/configuration) and probe `bd dolt status --json`:
- **Server shape:** durable only when the probe reports `external`, running, and the identity's host, port and database. Loopback names are one host. Otherwise `server-mismatch`, with nothing committed and nothing pushed.
- **Local shape:** needs `embedded`; best-effort commit, no remote.

Flags, JSON fields and exit codes are unchanged.

#### Scenario: A database from another repository is a mismatch

- **WHEN** the user layer sets `shape = "server"`, host `localhost`, port `3307`, `.beads/metadata.json` names `dolt_database = "zaphon"`, and the probe reports `external`, running, `127.0.0.1:3307`, database `tevel`
- **THEN** the result is not durable with reason `server-mismatch`, and no `bd dolt commit` runs

#### Scenario: A matching server commits once

- **WHEN** the identity and the probe agree on host, port and database, and the `issues` table is dirty
- **THEN** one `bd dolt commit` runs, and the result is durable and committed with `pushed` false

#### Scenario: The default shape is local

- **WHEN** no user layer sets `[tracker] shape` and the probe reports `embedded`
- **THEN** a claim is durable without a remote, with `pushed` false, and no push, pull or remote command runs

### Requirement: A failed or contradicting tracker probe halts a claim under the resolved identity

A probe that fails, is not a JSON object, or reports another mode SHALL report `mode-probe-failed`. A probe whose mode contradicts the resolved shape SHALL report `shape-mismatch`. An unreadable or invalid identity SHALL report `identity-invalid` before any bd command. Each SHALL be not durable and commit nothing, so a claim halts with `claim-replication-halted`. A local-shape claim SHALL never halt for lack of a remote.

#### Scenario: Server shape on embedded bd

- **WHEN** the user layer sets the server shape and the probe reports mode `embedded`
- **THEN** the result is not durable with reason `shape-mismatch`, its `mode` is `embedded`, the note names `~/.lotan/overlay/config.toml`, and no `bd dolt commit` runs

#### Scenario: Server shape without bd metadata

- **WHEN** the user layer sets the server shape and the tracker's `.beads/metadata.json` is absent
- **THEN** the result is not durable with reason `identity-invalid`, naming `.beads/metadata.json`, and no bd command runs

### Requirement: lotan drain deploy-auth manages repo-level blanket deploy authorization

`lotan drain deploy-auth [repo]` SHALL target a repo via positional `[repo]` or `--repo` (mutually exclusive) and route to the hub in worker mode or `_scheduler` in standalone mode. Grants require one of `--for`, `--expires`, or `--no-expiry` (plus optional `--note` <= 256 bytes); revokes use `--revoke`; bare reads emit `lotan.drain.deploy-auth/v1` under `--json`. Mutations SHALL exit `2` on invalid TTL or when `$LOTAN_RUN` is set.

#### Scenario: Grant requires explicit TTL or `--no-expiry`

- **WHEN** an operator runs `lotan drain deploy-auth --for 0s`, `--for -1h`, or `--expires 2020-01-01T00:00:00Z`
- **THEN** the command exits `2` and writes nothing to the journal or hub

#### Scenario: Grant with `--for 4h` and live JSON inspection

- **WHEN** an operator runs `lotan drain deploy-auth --for 4h --note "maint window"` and then `lotan drain deploy-auth --json`
- **THEN** the JSON output has `schema: "lotan.drain.deploy-auth/v1"`, `active: true`, `effective: true`, `status: "active"`, non-empty `grant.grant_id`, UTC `grant.expires_at`, and `grant.note: "maint window"`

#### Scenario: Hub reports the grant not in effect

- **WHEN** a hub-dispatched worker pane reads a fresh, connected hub mirror (or a hub-worker repository reads the hub) whose grant is active and unheld but whose reported `effective` is false
- **THEN** `lotan drain deploy-auth --json` exits `0` with `active: true`, `effective: false`, and a reason stating that lotan-server reports the grant not in effect

#### Scenario: Worker pane cannot grant or revoke deploy auth but can inspect read-only

- **WHEN** `$LOTAN_RUN` is set inside a sandboxed worker pane
- **THEN** `--for` and `--revoke` exit `2` without mutating state, while read-only `lotan drain deploy-auth --json` succeeds against `_scheduler` (standalone) or `<StateDir>/hub-state/deploy-auth.json` (`$LOTAN_HUB_LEASE`)

### Requirement: status and drain status surface active deploy authorization

`lotan status` and `lotan drain status` (text and `--json`) SHALL include live deploy-authorization state (`deploy_auth` in standalone JSON, omitted when inactive and unheld; `deployAuth` in hub-mode `protojson`; and a summary line with expiry or `BLOCKED BY DEPLOY HOLD`, even with zero drains active) whenever a grant is active or held. In a hub-worker repository `lotan status` reads the host's hub deploy-auth mirror and `lotan drain status` reads the hub.

#### Scenario: Active grant appears in `lotan status` and `lotan drain status`

- **WHEN** a standalone repo has an active blanket deploy grant
- **THEN** `lotan status` and `lotan drain status` display a deploy-auth line with expiry/no-expiry and note, and their `--json` outputs include `deploy_auth` with `active: true` and `grant_id`

#### Scenario: Hub-worker repository grant appears in `lotan status` from the mirror

- **WHEN** a hub-worker repository's grant is active on the hub and the host's fresh hub deploy-auth mirror carries it
- **THEN** `lotan status` displays the deploy-auth line (or `BLOCKED BY DEPLOY HOLD` when held) and its `--json` output includes `deploy_auth` with `active: true` and `grant_id`, while a missing, disconnected, stale or future-dated mirror shows no active grant (read offline, with no hub request; `<StateDir>/hub-state/deploy-auth.json`)

### Requirement: In-pane subagent broker CLI and MCP server with cross-family failover
`lotan` SHALL expose `lotan subagent run` (`lotan.subagent.run/v1`, exit `0`/`1`/`2`) and stdio MCP `lotan subagent mcp` (`lotan_run_subagent`), resolving 4-layer `agy-tiers.toml`/`tiers.toml`, overlay agents, and read-only `~/.lotan/usage.json` with `Setpgid` timeouts. Cross-family Claude reviews SHALL iterate `[antigravity] claude_review_order` (default `["agy", "pi"]`) across `agy --no-server -p` and `pi -p` on halt/429, degrading to `agy` Gemini if all fail.

#### Scenario: Cross-family Claude review honors `[antigravity] claude_review_order` and fails over on 429
- **WHEN** `claude_review_order = ["pi", "agy"]` (Neon builder on `agy`, Claude reviewer on `pi`) and `lotan subagent run --persona review-senior-engineer --parent-family gemini --prompt "Review diff" --json` runs
- **THEN** the broker invokes `pi -p` with `review-senior-engineer`'s Anthropic binding and read-only tool exclusions first (`backend: "pi-anthropic"`, `cross_family: true`, `degraded: false`)
- **AND** if Pi Anthropic is halted or returns HTTP 429, the broker automatically fails over to `agy --no-server -p` on `3p-*` Claude (`backend: "agy-3p"`), recording both attempts

#### Scenario: Default `claude_review_order = ["agy", "pi"]` prefers `agy` `3p-*` and fails over to `pi -p`
- **WHEN** `claude_review_order` is unset (defaults to `["agy", "pi"]`) and `agy` `3p-*` is halted in `~/.lotan/usage.json` or returns HTTP 429 while Pi Anthropic is available
- **THEN** the broker fails over to `pi -p` with `review-senior-engineer`'s Anthropic binding and emits `lotan.subagent.run/v1` with `backend: "pi-anthropic"`, `resolved_family: "claude"`, `cross_family: true`, `degraded: false`, and both attempts recorded

#### Scenario: Dual Claude exhaustion degrades to same-family Gemini with explicit metadata
- **WHEN** both `agy` `3p-*` and Pi Anthropic fail with exhaustion/429 (or Pi failover is unavailable) during a cross-family review
- **THEN** the broker executes `agy --no-server -p` on `review-senior-engineer`'s Gemini binding and emits `lotan.subagent.run/v1` with `backend: "agy-gemini"`, `resolved_family: "gemini"`, `cross_family: false`, and `degraded: true`

#### Scenario: Unknown persona or invalid flags exit 2 without invoking any model
- **WHEN** `lotan subagent run --persona no-such-persona --prompt "hi"` runs
- **THEN** the command exits `2` naming the unknown persona and invokes neither `agy` nor `pi`

### Requirement: Operator worker inspection and interactive steering via lotan attach --run
`lotan attach` SHALL accept `--run <run-id> [--follow] [--steer TEXT]` to stream `<StateRunDir>/worker-stream.jsonl`, surface pending `lotan ask` prompts, and send steering via atomic `steer-*.json` IPC. Combining `--run` with conductor-only flags (such as `--max-priority`) SHALL exit `2`. Invoking `lotan attach` without `--run` SHALL preserve existing conductor attachment behavior unchanged.

#### Scenario: Operator steers a live Agy ACP worker via `lotan attach --run --steer`
- **WHEN** an operator runs `lotan attach --run lotan-abc --steer "Check edge case X"` for an active ACP worker run
- **THEN** `lotan` writes an atomic `0600` `steer-*.json` into `lotan-abc`'s run directory and exits `0`

#### Scenario: Combining `--run` with `--max-priority` exits 2
- **WHEN** an operator runs `lotan attach --run lotan-abc --max-priority 1`
- **THEN** `lotan` exits `2` naming the conflicting flags without writing any registration or steering file
