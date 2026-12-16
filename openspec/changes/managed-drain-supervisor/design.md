# Design: Managed Drain & Supervisor Lifecycle (`managed-drain-supervisor`)

## Architecture Overview

The change layers five focused, testable components over Lotan's existing headless conductor (`lotan serve`), `flock`-backed election (`internal/election`), same-host supervisor registry (`internal/supervisor`), and multiplexer adapters (`internal/multiplexer`, `internal/herdrcore`):

1. **Repository Registry & Target Resolution (`internal/repos`):** Maintains an atomic `0600` `~/.lotan/repos.json` index keyed by `config.Layout.RepoKey`, auto-populated on runtime repository access, and resolves targets in strict `path -> alias -> owner/repo -> unique basename` order (failing closed on ambiguity).
2. **Conductor Liveness Probe (`internal/election/probe.go`):** Adds a read-only `Probe(stateDir)` helper that checks `flock(LOCK_EX|LOCK_NB)` on `<stateDir>/loop.lock` without creating files and reads the holder PID only when `EWOULDBLOCK` proves liveness.
3. **Detached Drain Runtime & OS Services (`internal/drainctl`, `internal/service`):** Launches detached `lotan --repo <root> serve` daemons (`setsid`, stdout/stderr appended to `<stateDir>/drain.log`), manages optional native per-repo OS units (`systemd --user` template `lotan-drain@.service` on Linux, LaunchAgent plists on macOS), and evaluates `--all` / boot selection (`len(drains.List) > 0 || entry.Autostart`).
4. **Interactive Supervisor Lifecycle (`internal/config`, `internal/herdrcore`, `internal/supervisor`):** Adds local-only `[supervisor]` launch settings (`command`, `cwd`, `multiplexer`, `session`, `pane_name`, `id`), `herdr-core` `LaunchSupervisor`/`CloseSupervisor` methods, and singleton-by-default `Start`/`Stop`/`Status`/`Attach` over interactive multiplexers.
5. **CLI Surface (`internal/cli`):** Upgrades global `--repo <target>`, adds `lotan repo`, `lotan drain start|stop|restart|logs`, `lotan supervisor start|stop|status|attach`, `lotan service install|uninstall|status`, and `lotan up` / `lotan down`.

### Package Dependency Graph

```text
internal/config (layout path helpers + [supervisor] launch config)
  ├── internal/election (Probe over loop.lock — Unix stdlib only)
  ├── internal/repos    (repos.json index + target resolution; imports config, fspath, unix)
  ├── internal/service  (systemd/launchd unit generation & runner seam; imports config, fspath, process)
  ├── internal/drainctl (setsid daemon + service delegation + boot selection; imports config, drains, election, fspath, repos, service, store)
  └── internal/supervisor (registry + brief + interactive pane lifecycle; imports config, fspath, herdrcore, multiplexer, ...)
        └── internal/cli (command handlers, upgraded discoverRepo, auto-registration)
```

No circular imports are introduced; `internal/multiplexer` remains a leaf package (`TestPackageImportsOnlyErrsAndTerm` preserved) and `internal/conductor` remains free of `internal/supervisor` / `internal/repos` / `internal/service`.

---

## 1. Repository Registry & Target Resolution (`internal/repos`)

### Storage & Concurrency

- **Path:** `config.ReposIndexPath(home)` → `<home>/.lotan/repos.json` (`0600`), locked via `<home>/.lotan/repos.lock` (`flock`, matching `internal/supervisor/registry.go:219-247`).
- **Private-path safety:** Every read/write goes through `fspath.OpenPrivateDir`, `fspath.OpenPrivateRegular`, `fspath.CreatePrivateRegular`, and atomic temp-file + rename via `fspath.WriteFileAt` (`0600`). Symlinked, foreign-owned, or over-permissive paths fail closed without modifying files. A corrupt JSON file is treated as empty on write (and returns an explicit error on read-only inspection).

### JSON Schema (`~/.lotan/repos.json`)

```json
{
  "schema_version": 1,
  "repos": {
    "<64-char-sha256-repo-key>": {
      "key": "<64-char-sha256-repo-key>",
      "root": "/abs/canonical/path/to/repo",
      "git_common_dir": "/abs/canonical/path/to/repo/.git",
      "owner_repo": "tehomio/lotan",
      "basename": "lotan",
      "aliases": ["lot"],
      "autostart": false,
      "last_seen": "2026-12-16T21:00:00Z"
    }
  }
}
```

- `owner_repo` is parsed best-effort from `git -C <root> remote get-url origin` (handling `git@host:owner/repo(.git)`, `ssh://git@host/owner/repo(.git)`, and `https://host/owner/repo(.git)`, normalized to lowercase `owner/repo`, empty when no `origin` remote exists or URL has no two-segment path).
- `aliases`: sorted unique list matching `^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`, globally unique across all entries in `repos.json` (enforced under `repos.lock` when adding an alias).
- `autostart`: explicit opt-in for `--all` / OS boot startup even when no drain entry is active.

### Auto-Population Boundary

- In `internal/cli/cli_paths.go:buildConfigWith`: after `resolveConfigWithLayout` succeeds, when `!tolerateStatePermission` (never inside worker OS sandboxes) and `layout.GitCommonDir != ""` (real Git repos only, not plain non-Git directories), invoke best-effort `repos.Touch(layout, now)` which upserts `key`, `root`, `git_common_dir`, `owner_repo`, `basename`, and `last_seen` while preserving existing `aliases` and `autostart`.
- Auto-population failure never fails the caller's command.
- Read-only inspection paths (`resolveConfig`, `lotan config`, `lotan repo list`, `lotan service status`) never write `repos.json`.

### Target Resolution Order (`repos.Resolve(home, target string) (Resolved, error)`)

1. **Path:** If `target` is path-like (`filepath.IsAbs(target)`, starts with `./`, `../`, `~`, or is `.` / `..`) OR `os.Stat(expanded)` succeeds on disk, resolve via `fspath.ExpandUser` + `fspath.ResolvePrefix` and return immediately (`Source: "path"`). This preserves 100% of existing `--repo /path`, `--repo ~/repo`, and `--repo ./rel` behavior (including refusing invalid `~otheruser` and missing explicit paths).
2. **Exact `repo_key` (internal unit lookup):** If `target` is a 64-character lowercase hex string matching a key in `repos.json`, return that entry (`Source: "key"`). This enables static `systemd` template units (`ExecStart=lotan --repo %i serve`) to resolve by `%i`.
3. **Alias:** Exact match against any entry's `aliases`. If >1 entry matches (corrupted/hand-edited file), fail closed listing all matching roots.
4. **`owner/repo`:** Case-insensitive match against `entry.OwnerRepo`. If >1 registered clones share the same `owner/repo`, fail closed listing every matching root and advising an alias or path.
5. **Unique basename:** Exact match against `entry.Basename`. If exactly 1 entry matches, return it; if >1 match, fail closed listing every matching root and advising `owner/repo`, an alias, or a path.
6. **Miss:** Return a clear error naming `target` (e.g., `unknown repository %q: not an existing path and matches no registered repo (alias, owner/repo, or basename)`), exiting `2`.

### Global `--repo` & Positional Targeting (`internal/cli`)

- `discoverRepo(explicit string)` in `internal/cli/cli_paths.go:63` delegates non-empty `explicit` to `repos.Resolve` (preserving `$LOTAN_REPO` verbatim resolution per `cli_paths.go:67-78` so worker pane exports stay unchanged).
- `lotan drain start|stop|restart|logs` accept an optional positional `<target>`:
  - Passing both `--repo <x>` and positional `<y>` exits `2` (usage error).
  - Passing `--all` with either `--repo` or positional `<target>` exits `2`.
  - Passing neither defaults to the cwd repository (`discoverRepo("")`).

---

## 2. Conductor Liveness Probe (`internal/election/probe.go`)

`internal/election/election.go:33-37` establishes the invariant that `loop.lock`'s `flock` is the sole liveness authority and the decimal PID inside `loop.lock` must never be read alone to decide liveness.

```go
type ProbeState struct {
	Running bool
	PID     int
}

func Probe(stateDir string) (ProbeState, error)
```

Behavior:
1. Open `filepath.Join(stateDir, LockFilename)` with `O_RDONLY` (no `O_CREATE`). If `fs.ErrNotExist`, return `ProbeState{Running: false}, nil`.
2. Call `syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)`:
   - If `err == nil`: no conductor holds the lock. Immediately `syscall.Flock(fd, syscall.LOCK_UN)`, close `fd`, and return `ProbeState{Running: false}, nil` (ignoring any stale PID bytes).
   - If `errors.Is(err, syscall.EWOULDBLOCK)`: a live conductor holds the lock. Read up to 32 bytes from `fd`, parse decimal PID (`> 0`), close `fd`, and return `ProbeState{Running: true, PID: pid}, nil`.
   - Any other error: close `fd` and return the error.

---

## 3. Detached Drain Daemon & OS Service Lifecycle (`internal/drainctl`, `internal/service`)

### Direct `setsid` Detached Daemon (`internal/drainctl`)

- **Binary resolution:** Resolve the running `lotan` executable via `os.Executable()` + `filepath.EvalSymlinks` (injectable `Executable` seam for tests, mirroring `internal/hubclient/autostart.go:152-167`).
- **Command launched:** `<lotan-bin> --repo <canonicalRepoRoot> [--multiplexer <mux>] [--session <session>] serve`.
  - Uses `lotan serve` because `runServeSubcommand` (`internal/cli/conduct.go:282-310`) already runs headless (`HomePaneID == nil`, `fleets.SourceServe`, no `RequireInside`), acquires `<stateDir>/loop.lock`, reconciles ticks, and spawns workers in the configured multiplexer.
- **Log file:** `filepath.Join(cfg.StateDir, "drain.log")` — for default home layouts, `~/.lotan/repos/<key>/state/drain.log`. Ensure parent directory is private (`fspath.EnsurePrivateDir(cfg.StateDir)` when default), open `O_CREATE|O_WRONLY|O_APPEND` with mode `0600`.
- **Detachment:** `cmd.Stdout = logf`, `cmd.Stderr = logf`, `cmd.Stdin = nil` (`/dev/null`), `cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}`.
- **Startup confirmation:** Wait up to `5s` polling `election.Probe(cfg.StateDir)` every `100ms` alongside a goroutine awaiting `cmd.Wait()`:
  - When `Probe` reports `Running: true`, return `Started` with `PID` and `LogPath`.
  - If the child exits before acquiring `loop.lock`, return an error containing the exit status and the last 20 lines of `drain.log` (e.g., invalid config or missing zellij session).
  - If `5s` elapses while the child is still alive without holding `loop.lock`, return a non-fatal warning or timeout error pointing at `drain.log`.
- **Idempotency (`Start`):** If `election.Probe(cfg.StateDir)` already reports `Running: true`, return `AlreadyRunning` (exit `0`) without spawning a second process.
- **Graceful stop (`Stop`):**
  1. If `Probe` reports `Running: false`, return `AlreadyStopped` (exit `0`).
  2. Verify `PID > 0` and send `SIGTERM` (`syscall.Kill(pid, syscall.SIGTERM)`).
  3. Poll `election.Probe(cfg.StateDir)` every `100ms` up to `10s` until `Running: false`.
  4. If still running after `10s`: if `--force` is set, send `SIGKILL` and wait up to `2s` for lock release; otherwise return an error advising `--force`.
- **Logs (`TailLogs`):** Reads `<stateDir>/drain.log`, printing the last `--lines N` (default `100`) lines, and when `-f`/`--follow` is set, tails appended bytes until `ctx.Done()` (`SIGINT`/`SIGTERM`). Missing log file returns a clear error (exit `1`).

### Native Per-Repo OS Services (`internal/service`)

`Manager` interface (with injectable `process.Runner`, `Home`, `GOOS`, `UID` seams so both Linux and macOS unit rendering and command dispatch are tested on any host):

#### Linux: `systemd --user`

- **Template unit path:** `~/.config/systemd/user/lotan-drain@.service` (`0644`):
  ```ini
  [Unit]
  Description=Lotan drain conductor (%i)
  After=network-online.target

  [Service]
  Type=simple
  EnvironmentFile=-%h/.lotan/repos/%i/service.env
  ExecStart=<resolved-lotan-bin> --repo %i serve
  Restart=on-failure
  RestartSec=5
  KillMode=process
  StandardOutput=append:%h/.lotan/repos/%i/state/drain.log
  StandardError=append:%h/.lotan/repos/%i/state/drain.log

  [Install]
  WantedBy=default.target
  ```
- **Per-repo environment file:** `~/.lotan/repos/<key>/service.env` (`0600`), written on `service install` capturing the operator's `PATH` (and optional `HC_TERMINAL_SOCKET` / `TMUX` / `ZELLIJ_SESSION_NAME` if explicitly configured or passed via `--multiplexer`/`--session`), scrubbed of newlines/control characters.
- **`KillMode=process` is load-bearing:** stopping or restarting `lotan-drain@<key>.service` signals only the conductor process and never kills running worker processes/panes.
- **Availability check:** `systemctl --user show-environment` exits `0`.
- **Instance unit name:** `lotan-drain@<repoKey>.service`.
- **Commands:**
  - `install`: write template unit + `service.env`, `systemctl --user daemon-reload`, `systemctl --user enable [--now] lotan-drain@<key>.service`.
  - `uninstall`: `systemctl --user disable --now lotan-drain@<key>.service`, remove `service.env`; if no enabled `lotan-drain@*.service` instances remain (or `--all`), remove template unit and `daemon-reload`.
  - `start` / `stop` / `restart`: `systemctl --user start|stop|restart lotan-drain@<key>.service`.
  - `status`: `systemctl --user is-enabled` + `is-active`.

#### macOS: `launchd` LaunchAgents

- **Per-repo plist path:** `~/Library/LaunchAgents/io.tehom.lotan.drain.<key>.plist` (`0644`):
  - `Label`: `io.tehom.lotan.drain.<key>`
  - `ProgramArguments`: `[<resolved-lotan-bin>, "--repo", <canonicalRepoRoot>, "serve"]`
  - `EnvironmentVariables`: `{ "PATH": <captured-PATH> }`
  - `KeepAlive`: `{ "SuccessfulExit": false }` (auto-restarts on crash, stays stopped on clean exit/bootout)
  - `RunAtLoad`: `true`
  - `AbandonProcessGroup`: `true` (load-bearing macOS equivalent of `KillMode=process` so stopping the daemon never kills worker panes)
  - `StandardOutPath` / `StandardErrorPath`: `~/.lotan/repos/<key>/state/drain.log`
- **Availability check:** `launchctl print gui/<uid>` exits `0`.
- **Commands:**
  - `install`: write plist with `RunAtLoad=true`; unless `--no-start`, call `launchctl bootstrap gui/<uid> <plist>` (when `--no-start` is set, write the plist without calling `launchctl bootstrap`).
  - `uninstall`: `launchctl bootout gui/<uid>/io.tehom.lotan.drain.<key>` (ignore not-loaded), remove plist.
  - `start` / `stop` / `restart`: `launchctl bootstrap` / `launchctl bootout` / `launchctl kickstart -k gui/<uid>/io.tehom.lotan.drain.<key>`.

#### Delegation & Fallback Rule

When `lotan drain start|stop|restart` runs for a repo:
- Check `service.IsInstalled(key) && service.IsAvailable()`.
- If `true`: delegate `start`/`stop`/`restart` to the OS service manager so `systemd`/`launchd` does not fight manual `SIGTERM`s by auto-restarting a stopped daemon.
- If `false`: use direct `setsid` daemon management in `internal/drainctl`.

### `--all` / Boot Selection (`drainctl.SelectBootRepos`)

Iterates all entries in `~/.lotan/repos.json` (sorted by `root` for determinism):
1. If `entry.Root` no longer exists on disk, record a non-fatal warning and skip.
2. Include `entry` if:
   - `entry.Autostart == true`, **OR**
   - `drains.List(store.New(cfg, nil))` returns at least 1 active drain entry (read-only; missing state dir yields empty list, no error).
3. Used by `lotan drain start --all`, `lotan up --all`, and `lotan service install --all`.
4. For `lotan drain stop --all` and `lotan down --all`, iterate all registered repos whose drain is currently running (`election.Probe` or active OS unit), regardless of whether its drains have since emptied.

---

## 4. `[supervisor]` Launch Config & Interactive Pane Lifecycle

### Config Schema (`internal/config/supervisor.go`)

Extend `config.Supervisor` (already strictly local-only — omitted from `committableKeys` and refused in committed `.agents/lotan.toml` before decode):

```go
type Supervisor struct {
	Command     StringList         `toml:"command"`
	Cwd         string             `toml:"cwd"`
	Multiplexer string             `toml:"multiplexer"`
	Session     string             `toml:"session"`
	PaneName    string             `toml:"pane_name"`
	ID          string             `toml:"id"`
	Alerts      SupervisorAlerts   `toml:"alerts"`
	Renovate    SupervisorRenovate `toml:"renovate"`
}
```

- **Defaults (`DefaultSupervisor`):**
  - `Command: []string{}` (unset by default; `lotan supervisor start` fails closed with an actionable error naming `[supervisor] command` in `~/.lotan/config.toml` when empty)
  - `Cwd: ""` (defaults to user home `~` at launch time)
  - `Multiplexer: ""` (inherits `[multiplexer] backend` / `multiplexer.Detect`)
  - `Session: ""` (inherits `[zellij] session` / env)
  - `PaneName: "lotan-supervisor"`
  - `ID: ""` (defaults to `<hostname>`)
- **Validation (`validateSupervisor`):**
  - `supervisor.command`: each element non-empty, no control characters (newlines/NULs).
  - `supervisor.cwd`: when non-empty, no control characters, expandable via `fspath.ExpandUser`.
  - `supervisor.multiplexer`: when non-empty, valid `multiplexer.Backend` and NOT `"headless"` (`supervisor.multiplexer cannot be "headless": supervisor requires an interactive multiplexer pane`).
  - `supervisor.session`: when non-empty, passes `config.RequireSessionName`.
  - `supervisor.pane_name`: non-empty, no control characters.
  - `supervisor.id`: when non-empty, matches `^[A-Za-z0-9._:@-]+$`, max 128 chars.
- **Standalone loader:** `config.LoadSupervisor(home string) (Supervisor, error)` mirroring `LoadServer` / `LoadSupervisorAlerts` for outside-git invocations (`lotan supervisor start`, `lotan up --all`).
- **`decodeSupervisor`:** Preserves layered scalar overrides (`command`, `cwd`, `multiplexer`, `session`, `pane_name`, `id`) alongside existing `alerts` and `renovate` merge logic.
- **`lotan config` JSON:** Extend `configSupervisorDocument` in `internal/cli/config_cmd.go` with `command`, `cwd`, `multiplexer`, `session`, `pane_name`, `id` (non-nil empty `[]` for `command`) and update the 4 `TestConfigGolden` fixtures.

### `herdr-core` Supervisor Terminal Primitives (`internal/herdrcore/client.go`)

`herdrcore.CLI.ClosePane` intentionally refuses any terminal that does not carry both `lotan.fleet` and `lotan.bead` (`client.go:389-393`). Add three dedicated methods preserving that boundary:
- `LaunchSupervisor(supervisorID, name string, argv []string, cwd string) (string, error)`:
  - Validates `supervisorID` and `name` via `checkValue` and `argv` non-empty.
  - Runs `hc run --bg --no-parent --no-notify --json --cwd=<cwd> --label=lotan.supervisor=<supervisorID> --label=task=<name> -- <argv...>`, returning the new terminal address (`tN`).
- `SupervisorLive(paneID string) (bool, error)`:
  - Calls `c.get(paneID)` and returns `found && rec.State == stateLive, nil` (propagating non-not-found errors). Used by `internal/supervisor` for live-pane verification since `Snapshot()` intentionally excludes supervisor-only terminals.
- `CloseSupervisor(paneID string) error`:
  - Calls `c.get(paneID)`. If not found, returns `nil` (idempotent).
  - Refuses any terminal where `rec.Labels[LabelSupervisor] == ""` (cannot kill foreign terminals).
  - Kills (if `stateLive`) and removes (`hc rm` retry loop), mirroring `ClosePane`.

### Interactive Supervisor Lifecycle (`internal/supervisor/lifecycle.go`)

- **Backend resolution:** Resolve multiplexer from flag `--multiplexer` > `[supervisor] multiplexer` > `[multiplexer] backend` > `multiplexer.Detect`. Refuse `headless` with an explicit error.
- **Singleton & live-pane verification (`Start`):**
  1. Call `DiscoverSameHost` to find candidate live entries on this host.
  2. For each candidate, verify the recorded `TerminalID` is actually alive in its multiplexer (`herdr-core`: `hc.SupervisorLive(TerminalID)`; other backends: `Snapshot()` contains `PaneID == TerminalID`, or best-effort `DumpScreen`). Prune dead entries from `registry.json` via `RemoveRegistry` so a closed pane never blocks a fresh start!
  3. If a live supervisor pane remains and `!opts.New`: return `AlreadyRunning` (exit `0`) with its `SupervisorID`, `MuxBackend`, and `TerminalID`.
  4. Resolve `argv` from `[supervisor] command` (fail closed if empty), `cwd` from `[supervisor] cwd` (default `home`), `id` from `--id` > `[supervisor] id` > `<hostname>` (or `<hostname>-<short-suffix>` when `--new` is passed and `<hostname>` is already live).
  5. Spawn the interactive pane with `LOTAN_SUPERVISOR_ID=<id>` and `LOTAN_SUPERVISOR_MANAGED=1` in its environment (via `env` prefix or backend env):
     - `herdr-core`: `hc.LaunchSupervisor(id, paneName, wrappedArgv, cwd)`
     - `tmux` / `zellij` / `herdr`: `NewTab("", paneName, cwd)` (or `NewGroup`+`NewTab` on `herdr`) + `NewPane(tabID, paneName, wrappedArgv, cwd, true)`.
  6. Seed `~/.lotan/supervisor/registry.json` immediately via `UpsertRegistry` with the new `SupervisorID`, `Host`, `TerminalID`, `MuxBackend`, `Session`, and `now` (subsequent heartbeats from the running supervisor will refresh it).
- **`Stop`:**
  - Discovers live same-host supervisors; selects `--id <id>` or all (when `--all` or singleton). If multiple are live and neither `--id` nor `--all` is given, fail closed listing live IDs.
  - Closes each target pane (`CloseSupervisor` on `herdr-core`, `ClosePane` on `tmux`/`zellij`/`herdr`), removes from `registry.json`, and sends best-effort Hub `--offline` when `[server] enabled == true`.
  - If none are running, return `AlreadyStopped` (exit `0`).
- **`Status`:**
  - Lists discovered same-host supervisors with live-pane verification (`pane_alive`), `mux_backend`, `terminal_id`, `session`, and `last_seen`.
- **`Attach`:**
  - Focuses the live supervisor pane via `FocusPane(terminalID)` (selecting by `--id` or singleton; failing closed if none running or ambiguous).

---

## 5. CLI Contracts & JSON Schemas (`internal/cli`)

All new commands accept both global `--json` and subcommand `--json` (matching `lotan drain status` and `lotan supervisor alerts`).

| Command | Purpose | JSON Schema |
|---|---|---|
| `lotan repo list [--json]` | List registered repos with key, root, `owner_repo`, aliases, `autostart`, running state, active drain count | `lotan.repo.list/v1` |
| `lotan repo register [path] [--alias NAME] [--autostart]` | Register or update a repository in `~/.lotan/repos.json` | `lotan.repo.entry/v1` |
| `lotan repo unregister <target>` | Remove a repository from `~/.lotan/repos.json` (does not delete repo files) | — |
| `lotan repo alias <target> <alias> [--remove]` | Add or remove an alias for a registered repo | `lotan.repo.entry/v1` |
| `lotan repo autostart <target> on\|off` | Set explicit boot/autostart flag | `lotan.repo.entry/v1` |
| `lotan drain start [<target> \| --all] [--json]` | Start detached drain daemon(s) (idempotent; uses OS service if installed) | `lotan.drain.control/v1` |
| `lotan drain stop [<target> \| --all] [--force] [--json]` | Stop drain daemon(s) (idempotent; uses OS service if installed) | `lotan.drain.control/v1` |
| `lotan drain restart [<target> \| --all] [--json]` | Restart drain daemon(s) | `lotan.drain.control/v1` |
| `lotan drain logs [<target>] [--lines N] [-f\|--follow]` | Print or follow `<stateDir>/drain.log` | — |
| `lotan supervisor start [--id ID] [--new] [--json]` | Launch singleton interactive supervisor pane (idempotent) | `lotan.supervisor.control/v1` |
| `lotan supervisor stop [--id ID \| --all] [--json]` | Stop live supervisor pane(s) and clear registry | `lotan.supervisor.control/v1` |
| `lotan supervisor status [--json]` | Show live same-host supervisors and pane liveness | `lotan.supervisor.status/v1` |
| `lotan supervisor attach [--id ID]` | Focus the live supervisor pane | — |
| `lotan service install [<targets...> \| --all] [--no-start] [--json]` | Install/enable native OS service units (`systemd --user` / `launchd`) | `lotan.service.status/v1` |
| `lotan service uninstall [<targets...> \| --all] [--json]` | Disable and remove OS service units | `lotan.service.status/v1` |
| `lotan service status [--json]` | Show OS service backend availability and per-repo unit state | `lotan.service.status/v1` |
| `lotan up [<targets...> \| --all] [--no-supervisor] [--json]` | Ensure supervisor is running and start target drain daemon(s) | `lotan.up/v1` |
| `lotan down [<targets...> \| --all] [--supervisor] [--force] [--json]` | Stop target drain daemon(s) and optionally supervisor (`--supervisor`/`--all`) | `lotan.down/v1` |

### `lotan.up/v1` & `lotan.down/v1` Shape

```json
{
  "schema": "lotan.up/v1",
  "supervisor": {
    "action": "started|already_running|skipped",
    "supervisor_id": "workstation",
    "mux_backend": "herdr-core",
    "terminal_id": "t14"
  },
  "drains": [
    {
      "repo_key": "<64-hex>",
      "repo_root": "/abs/path/to/repo",
      "action": "started|already_running",
      "runtime": "systemd-user|launchd|setsid",
      "pid": 12345,
      "log_path": "/home/u/.lotan/repos/<key>/state/drain.log"
    }
  ]
}
