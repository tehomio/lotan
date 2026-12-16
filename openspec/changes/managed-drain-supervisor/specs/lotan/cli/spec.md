# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: Repository registry (`~/.lotan/repos.json`) and target resolution
Lotan SHALL maintain a private repository index at `~/.lotan/repos.json` (`0600`, atomic `flock`-guarded writes), auto-populated on runtime Git repository access and manageable via `lotan repo list|register|unregister|alias|autostart`. Target resolution SHALL follow `path -> exact repo_key -> alias -> owner/repo -> unique basename` and fail closed (exit `2`) listing every conflicting path on ambiguity.

#### Scenario: Global `--repo` resolves a registered alias, `owner/repo`, or unique basename
- **WHEN** `/work/acme/lotan` is registered with `owner_repo: "acme/lotan"`, `basename: "lotan"`, and alias `"lot"`, and the operator runs `lotan --repo lot status`, `lotan --repo acme/lotan status`, or `lotan --repo lotan status` from outside the repository
- **THEN** each invocation resolves `/work/acme/lotan` and runs `status` against that repository

#### Scenario: Ambiguous basename fails closed
- **WHEN** both `/work/a/app` and `/work/b/app` are registered in `~/.lotan/repos.json` and the operator runs `lotan --repo app status`
- **THEN** the command exits `2` without modifying state and prints both `/work/a/app` and `/work/b/app`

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

### Requirement: Managed interactive supervisor lifecycle (`lotan supervisor start|stop|status|attach`)
`lotan supervisor` SHALL provide `start`, `stop`, `status`, and `attach`. `start` SHALL launch `[supervisor] command` in an interactive multiplexer pane (refusing `headless` or unset command with exit `2`), enforcing a single live supervisor per host by default after pruning dead registry panes. `stop` SHALL close the target pane(s) and clear their registry entries; `status` SHALL report live supervisors (`lotan.supervisor.status/v1`); `attach` SHALL focus the live pane.

#### Scenario: Singleton supervisor start is idempotent and prunes dead panes
- **WHEN** `[supervisor] command = ["pi", "/skill:lotan-supervisor"]` is configured and `lotan supervisor start` runs
- **THEN** it launches one interactive multiplexer pane, records it in `~/.lotan/supervisor/registry.json`, and a second `lotan supervisor start` exits `0` reporting `already_running` without launching a second pane
- **AND** if that pane is closed externally, a subsequent `lotan supervisor start` prunes the dead registry entry and launches a replacement pane

### Requirement: Combined startup and shutdown (`lotan up` / `lotan down`)
`lotan up [<targets...> | --all] [--no-supervisor] [--json]` SHALL ensure the singleton interactive supervisor pane is running (unless `--no-supervisor`) and start drain daemons for the specified targets, cwd repository, or `--all` boot-eligible repositories (`lotan.up/v1`). `lotan down [<targets...> | --all] [--supervisor] [--force] [--json]` SHALL stop targeted drain daemons and stop the supervisor pane(s) when `--supervisor` or `--all` is passed (`lotan.down/v1`).

#### Scenario: `lotan up` and `lotan down` orchestrate supervisor and drains together
- **WHEN** the operator runs `lotan up --all`
- **THEN** the supervisor pane is ensured live and every boot-eligible repository's drain daemon is started
- **AND** running `lotan down` stops the targeted drain daemon(s) while leaving the supervisor running
- **AND** running `lotan down --all` stops all running drain daemons and the supervisor pane

## MODIFIED Requirements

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
