# Tasks: Managed Drain & Supervisor Lifecycle (`managed-drain-supervisor`)

Dependency-ordered, file-disjoint work packages mapped to lifecycle `package_owners` (`junior-engineer`, `mid-engineer`, `senior-engineer`).

## T1 — Repository registry & target resolution (`internal/repos`, `internal/config/layout.go`)

- [ ] 1.1 Implement `~/.lotan/repos.json` private index, auto-upsert, and `path -> alias -> owner/repo -> unique basename` resolver (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** none
- **Files:**
  - `internal/config/layout.go`
  - `internal/repos/repos.go` (new)
  - `internal/repos/resolve.go` (new)
  - `internal/repos/repos_test.go` (new)
- **Work:**
  - Add pure path helper `config.ReposIndexPath(home string) string` (`<home>/.lotan/repos.json`) in `internal/config/layout.go`.
  - Implement atomic `0600` registry storage in `internal/repos/repos.go` under `flock` (`repos.lock`) using `fspath.OpenPrivateDir`, `fspath.OpenPrivateRegular`, `fspath.CreatePrivateRegular`, and `fspath.WriteFileAt`: `Touch` (upsert preserving `aliases`/`autostart`), `Remove`, `SetAlias` (enforcing global alias uniqueness), `RemoveAlias`, `SetAutostart`, `List`, and `ParseOriginOwnerRepo` (SSH/HTTPS remote URL normalization).
  - Implement `Resolve(home, target string)` in `internal/repos/resolve.go` enforcing `path -> exact repo_key -> alias -> owner/repo -> unique basename`, failing closed with all conflicting paths on ambiguity and returning a clear error on miss.
  - Add behavioral unit tests in `repos_test.go` (isolating `HOME` with `t.TempDir()`).
- **Acceptance criteria:**
  - Resolution strictly follows `path -> alias -> owner/repo -> unique basename` (plus 64-hex `key`).
  - Ambiguous `owner/repo` or basename fails closed naming every conflicting canonical path.
  - Concurrent `Touch`/`SetAlias` calls under `flock` preserve `0600` permissions and never corrupt JSON or lose aliases.
  - `go test ./internal/config/... ./internal/repos/...` passes.

## T2 — Local-only `[supervisor]` launch configuration (`internal/config`)

- [ ] 2.1 Add `[supervisor]` launch keys (`command`, `cwd`, `multiplexer`, `session`, `pane_name`, `id`), standalone loader, and validation (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** none *(parallel with T1)*
- **Files:**
  - `internal/config/supervisor.go`
  - `internal/config/supervisor_test.go`
  - `internal/config/enterprise_test.go`
- **Work:**
  - Add `Command StringList`, `Cwd string`, `Multiplexer string`, `Session string`, `PaneName string`, and `ID string` to `config.Supervisor` with defaults (`PaneName: "lotan-supervisor"`, `Command: []string{}`).
  - Update `decodeSupervisor` to decode scalar `[supervisor]` fields across layers without clobbering `Alerts`/`Renovate`.
  - Add `LoadSupervisor(home string) (Supervisor, error)` mirroring `LoadServer`/`LoadSupervisorAlerts`.
  - Extend `validateSupervisor` to refuse `supervisor.multiplexer = "headless"`, control characters, invalid `session`/`id`, or unexpandable `~otheruser` in `cwd`.
  - Add unit tests in `supervisor_test.go` and committed-layer refusal coverage in `enterprise_test.go`.
- **Acceptance criteria:**
  - Committed `.agents/lotan.toml` setting `[supervisor] command = [...]` fails load before decode naming the key and local layer.
  - `supervisor.multiplexer = "headless"` fails validation naming `supervisor.multiplexer`.
  - `LoadSupervisor` loads `~/.lotan/config.toml` outside any repository and returns defaults when the file or table is absent.
  - `go test ./internal/config/...` passes.

## T3 — Read-only conductor liveness probe (`internal/election`)

- [ ] 3.1 Add `election.Probe(stateDir)` over `loop.lock` (`junior-engineer`)

- **Owner:** `junior-engineer`
- **Depends on:** none *(parallel with T1, T2)*
- **Files:**
  - `internal/election/probe.go` (new)
  - `internal/election/probe_test.go` (new)
- **Work:**
  - Add `ProbeState{Running bool, PID int}` and `Probe(stateDir string) (ProbeState, error)`.
  - Open `<stateDir>/loop.lock` read-only without `O_CREATE`; return `Running: false` on `fs.ErrNotExist`.
  - Probe `syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)`: on success, immediately unlock and return `Running: false` (ignoring stale PID bytes); on `syscall.EWOULDBLOCK`, read decimal PID and return `Running: true, PID`.
  - Add behavioral tests covering missing lock, unlocked stale PID file, and live held lock.
- **Acceptance criteria:**
  - `Probe` creates no files or directories.
  - Stale PID bytes in an unlocked `loop.lock` report `Running: false`.
  - An actively held `Election` lock reports `Running: true` with the holder's PID.
  - `go test ./internal/election/...` passes.

## T4 — `herdr-core` supervisor terminal launch & close (`internal/herdrcore`)

- [ ] 4.1 Add `LaunchSupervisor`, `SupervisorLive`, and `CloseSupervisor` to `herdrcore.CLI` (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** none *(parallel with T1, T2, T3)*
- **Files:**
  - `internal/herdrcore/client.go`
  - `internal/herdrcore/herdrcore_test.go`
- **Work:**
  - Add `LaunchSupervisor(supervisorID, name string, argv []string, cwd string) (string, error)` invoking `hc run --bg --no-parent --no-notify --json --cwd=<cwd> --label=lotan.supervisor=<id> --label=task=<name> -- <argv...>`.
  - Add `SupervisorLive(paneID string) (bool, error)` over `c.get(paneID)` returning `found && rec.State == stateLive, nil`.
  - Add `CloseSupervisor(paneID string) error` verifying `rec.Labels[LabelSupervisor] != ""` before `hc kill` + `hc rm` retry loop; return `nil` when already gone and refuse unlabelled foreign terminals.
  - Keep `ClosePane` strictly scoped to fleet workers (`LabelFleet` + `LabelBead`).
  - Add unit tests in `herdrcore_test.go` using `NewFakeHC()`.
- **Acceptance criteria:**
  - `LaunchSupervisor` stamps `lotan.supervisor` and `task` labels and returns the spawned terminal address.
  - `SupervisorLive` returns `true` for live terminals and `false` for finished/missing terminals.
  - `CloseSupervisor` closes a `lotan.supervisor`-labelled terminal, succeeds idempotently when gone, and refuses unlabelled foreign terminals.
  - Existing `ClosePane` refusal tests remain green.
  - `go test ./internal/herdrcore/...` passes.

## T5 — Detached drain daemon controller & OS service manager (`internal/service`, `internal/drainctl`)

- [ ] 5.1 Implement `systemd --user` / `launchd` service units and `setsid` drain daemon controller with boot selection (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** T1, T3
- **Files:**
  - `internal/service/service.go` (new)
  - `internal/service/systemd.go` (new)
  - `internal/service/launchd.go` (new)
  - `internal/service/service_test.go` (new)
  - `internal/drainctl/drainctl.go` (new)
  - `internal/drainctl/drainctl_test.go` (new)
- **Work:**
  - Implement `internal/service` with injectable `Runner`, `GOOS`, `Home`, and `UID` seams:
    - Linux `systemd --user` template `~/.config/systemd/user/lotan-drain@.service` (`KillMode=process`, `Restart=on-failure`, `EnvironmentFile=-%h/.lotan/repos/%i/service.env`, `ExecStart=<bin> --repo %i serve`, `StandardOutput/Error=append:...drain.log`) + `service.env` (`0600`).
    - macOS LaunchAgent `~/Library/LaunchAgents/io.tehom.lotan.drain.<key>.plist` (`AbandonProcessGroup=true`, `KeepAlive.SuccessfulExit=false`, `RunAtLoad=true`).
    - `IsAvailable`, `IsInstalled`, `Install`, `Uninstall`, `Start`, `Stop`, `Restart`, `Status`.
  - Implement `internal/drainctl`:
    - `Start` / `Stop` / `Restart`: delegate to `service.Manager` when unit is installed & manager is available; otherwise spawn detached `setsid` `lotan --repo <root> serve` logging to `<stateDir>/drain.log` (`0600`), confirm `loop.lock` acquisition (reporting log tail on early crash), and stop via `SIGTERM` → wait lock release → optional `SIGKILL`.
    - `TailLogs` (`--lines N`, `--follow`).
    - `SelectBootRepos(home)` returning registered repos with `len(drains.List) > 0 || entry.Autostart` (skipping missing roots with warning).
  - Add behavioral unit tests in `service_test.go` and `drainctl_test.go`.
- **Acceptance criteria:**
  - Rendered systemd unit sets `KillMode=process` and `Restart=on-failure`; rendered LaunchAgent plist sets `AbandonProcessGroup=true`.
  - `drainctl.Start`/`Stop` delegate to OS service when installed and available, and fall back to `setsid` otherwise.
  - `Start` is idempotent when `loop.lock` is held and surfaces log tail when child exits early.
  - `SelectBootRepos` includes repos with active drains OR `autostart = true`, and skips missing directories without aborting.
  - `go test ./internal/service/... ./internal/drainctl/...` passes.

## T6 — Interactive supervisor pane lifecycle (`internal/supervisor`)

- [ ] 6.1 Implement singleton interactive supervisor `Start`, `Stop`, `Status`, and `Attach` (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** T2, T4 *(parallel with T5)*
- **Files:**
  - `internal/supervisor/lifecycle.go` (new)
  - `internal/supervisor/lifecycle_test.go` (new)
- **Work:**
  - Implement `Start`, `Stop`, `Status`, and `Attach` in `internal/supervisor/lifecycle.go` with injectable multiplexer/client seams.
  - Enforce singleton by default: discover live same-host entries via `DiscoverSameHost`, verify pane liveness in the multiplexer (`herdrcore.SupervisorLive` on `herdr-core`, `Snapshot` on other backends), prune dead entries from `registry.json`, return `AlreadyRunning` if live (unless `New: true`).
  - Refuse `headless` backend and empty `[supervisor] command`.
  - Launch via `herdrcore.LaunchSupervisor` on `herdr-core` or `NewTab`+`NewPane` on `tmux`/`zellij`/`herdr`, injecting `LOTAN_SUPERVISOR_ID=<id>` and `LOTAN_SUPERVISOR_MANAGED=1`, and seed `registry.json`.
  - Implement `Stop` (close pane via `CloseSupervisor`/`ClosePane`, remove registry entry, best-effort Hub offline), `Status` (live + `pane_alive`), and `Attach` (`FocusPane`).
  - Add unit tests in `lifecycle_test.go`.
- **Acceptance criteria:**
  - `Start` is idempotent when a live supervisor pane exists, prunes dead registry entries and relaunches when the pane is gone, and allows a second instance with `New: true`.
  - `Start` fails closed on `headless` backend or empty `[supervisor] command`.
  - `Stop` closes the pane, cleans `registry.json`, and succeeds idempotently when none is running.
  - `go test ./internal/supervisor/...` passes.

## T7 — CLI wiring: `--repo` resolution, `repo`, `drain`, `supervisor`, `service`, `up`/`down`, and `config` JSON (`internal/cli`)

- [ ] 7.1 Wire upgraded `--repo`, auto-registration, `lotan repo`, `lotan drain start|stop|restart|logs`, `lotan supervisor start|stop|status|attach`, `lotan service`, `lotan up|down`, and `lotan config` JSON (`senior-engineer`)

- **Owner:** `senior-engineer`
- **Depends on:** T1, T2, T5, T6
- **Files:**
  - `internal/cli/cli_paths.go`
  - `internal/cli/cli_paths_test.go`
  - `internal/cli/config_cmd.go`
  - `internal/cli/testdata/golden/TestConfigGolden/synthesised-layer.golden`
  - `internal/cli/testdata/golden/TestConfigGolden/telemetry-from-environment-layer.golden`
  - `internal/cli/testdata/golden/TestConfigGolden/telemetry-routing-and-disabled.golden`
  - `internal/cli/testdata/golden/TestConfigGolden/worker-command-from-environment.golden`
  - `internal/cli/repo_cmd.go` (new)
  - `internal/cli/repo_cmd_test.go` (new)
  - `internal/cli/drain_cmd.go`
  - `internal/cli/drain_daemon_cmd.go` (new)
  - `internal/cli/drain_daemon_cmd_test.go` (new)
  - `internal/cli/supervisor_cmd.go`
  - `internal/cli/supervisor_cmd_test.go`
  - `internal/cli/service_cmd.go` (new)
  - `internal/cli/service_cmd_test.go` (new)
  - `internal/cli/up_cmd.go` (new)
  - `internal/cli/up_cmd_test.go` (new)
  - `internal/cli/argv.go`
  - `internal/cli/dispatch.go`
  - `internal/cli/admission_cmd.go`
- **Work:**
  - Update `discoverRepo` in `cli_paths.go` to resolve `--repo <target>` via `repos.Resolve`, and add best-effort `repos.Touch` in `buildConfigWith` when `!tolerateStatePermission && layout.GitCommonDir != ""`.
  - Expose new `[supervisor]` launch fields in `configSupervisorDocument` (`config_cmd.go`) and update the 4 `TestConfigGolden` fixtures.
  - Add `lotan repo` (`list`, `register`, `unregister`, `alias`, `autostart`), `lotan drain` (`start`, `stop`, `restart`, `logs` with positional `<target>` and `--all`), `lotan supervisor` (`start`, `stop`, `status`, `attach`), `lotan service` (`install`, `uninstall`, `status`), and `lotan up` / `lotan down`, registering them in `dispatch.go`, `argv.go`, and `admissionRootUsage` in `admission_cmd.go`.
  - Update `runSupervisorHeartbeat` default ID fallback to check `LOTAN_SUPERVISOR_ID` before `<host>:<terminal>`.
  - Add behavioral CLI tests for every new command family, positional vs `--repo` conflict refusals, `--all` selection, and JSON schemas.
- **Acceptance criteria:**
  - `lotan --repo <alias|owner/repo|basename> status` resolves registered repos and fails closed on ambiguity.
  - `lotan drain start|stop|restart|logs` accept positional `<target>`, default to cwd, and reject simultaneous `--repo` + positional target with exit `2`.
  - `lotan up` ensures supervisor + starts target drains; `lotan down` stops drains and stops supervisor only with `--supervisor` or `--all`.
  - `TestConfigGolden` and `go test ./internal/cli/...` pass.

## T8 — Reference documentation, OpenSpec registry & full verification

- [ ] 8.1 Update docs and OpenSpec registry, then run the full verification gate (`junior-engineer`)

- **Owner:** `junior-engineer`
- **Depends on:** T7
- **Files:**
  - `docs/scheduler-drains.md`
  - `docs/scheduler-enterprise.md`
  - `.agents/docs/reference/scheduler-cli.md`
  - `openspec/specs/lotan/README.md`
- **Work:**
  - Document managed drain daemons (`drain start|stop|restart|logs`), `lotan repo`, `lotan service`, `lotan up|down`, and local-only `[supervisor]` launch config keys.
  - Record `managed-drain-supervisor` deltas in `openspec/specs/lotan/README.md`.
  - Run full verification gate:
    - `mise run go:generate`
    - `mise run go:adapters:check`
    - `mise run go:context:lint`
    - `mise run go:lint`
    - `mise run repo:lint`
    - `mise run go:test`
- **Acceptance criteria:**
  - All listed verification commands exit `0` with no untracked generated artifacts.
