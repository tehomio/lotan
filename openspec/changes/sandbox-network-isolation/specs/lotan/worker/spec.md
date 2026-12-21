# lotan/worker Specification Delta

## MODIFIED Requirements

### Requirement: Pluggable OS sandbox wrapper
`worker.Run` SHALL support local-only `[worker.sandbox]` (`none`, `auto`, `sandbox-exec`, `bwrap`, or custom `command`) with `network` postures `full`, `isolated`, `none`, and `proxy-only`, failing closed if the requested binary, OS backend, or network posture cannot be provided. On Linux, `bwrap` SHALL unconditionally pass `--unshare-pid`, `--unshare-ipc`, `--unshare-uts`, and `--new-session`.

#### Scenario: Missing sandbox binary fails closed
- **WHEN** `[worker.sandbox] backend = "bwrap"` or `"auto"` is configured on a host lacking `bwrap` (or lacking `pasta` when `network = "isolated"`)
- **THEN** the worker refuses to spawn with a configuration error rather than executing unsandboxed or with shared host networking

#### Scenario: Linux `bwrap` isolates PID, IPC, UTS namespaces and detaches controlling session
- **WHEN** `bwrap` wraps a worker invocation on Linux
- **THEN** the generated command includes `--die-with-parent`, `--unshare-pid`, `--unshare-ipc`, `--unshare-uts`, and `--new-session`

#### Scenario: macOS `sandbox-exec` fails closed on `network = "isolated"`
- **WHEN** `[worker.sandbox] backend = "sandbox-exec"` (or `"auto"` on macOS) is configured with `network = "isolated"`
- **THEN** sandbox selection/wrapping fails closed with a configuration error instead of degrading to shared host networking

## ADDED Requirements

### Requirement: Per-runner Linux network namespace isolation via `pasta`
Under `network = "isolated"`, Linux `bwrap` SHALL wrap `bwrap` (omitting `--unshare-net`) in `pasta --quiet --config-net --no-pidns -t none -u none -T <none|ports> -U none --no-map-gw`. It SHALL auto-forward loopback `[tracker] server_port`, merge local-only `allow_host_ports`, and ALWAYS refuse the local `lotan-server` port. Loopback `/etc/resolv.conf` nameservers SHALL be forwarded via `pasta --dns-forward` and a read-only temp `/etc/resolv.conf` bind.

#### Scenario: Parallel isolated runners bind the same loopback port without colliding
- **WHEN** two Linux workers run concurrently under `backend = "bwrap"` and `network = "isolated"` and each binds `127.0.0.1:4173`
- **THEN** both binds succeed simultaneously, host loopback listeners (including `< 32768` and gateway-mapped addresses) are unreachable by default, and outbound TCP/UDP/DNS traffic works

#### Scenario: Loopback tracker and explicit `allow_host_ports` bridge selectively while refusing `lotan-server`
- **WHEN** `network = "isolated"` runs with a loopback `[tracker] server_port = 3307` and `allow_host_ports = [4318]`
- **THEN** `pasta` forwards only TCP ports `3307,4318` (`-T 3307,4318 -U none`), while adding the configured local `lotan-server` port (e.g. `7420`) to `allow_host_ports` fails closed before spawn

#### Scenario: Loopback `/etc/resolv.conf` (`systemd-resolved`) is bridged transparently
- **WHEN** host `/etc/resolv.conf` lists `nameserver 127.0.0.53` and a worker starts under `network = "isolated"`
- **THEN** `pasta` receives `--dns-forward 169.254.0.53 --dns-host 127.0.0.53`, `bwrap` read-only binds a generated `resolv.conf` naming `169.254.0.53` (preserving `search`/`options`), and `Cleanup` removes the temp file after exit

### Requirement: Process-group termination for wrapped network-isolated sandboxes
When a sandbox wrapper sets `WrapResult.ProcessGroup = true` (Linux `pasta` wrapping `bwrap`), `worker.Run` SHALL launch the child in its own process group (`Setpgid: true`), deliver `SIGINT`/`SIGTERM`/`SIGHUP` to `-pgid` (including in the post-Start catch-up window), and journal `-int(signal)` on `worker.finished` when a signalled wrapper exits `0` or `128+signal`.

#### Scenario: Reaping a `pasta`-wrapped worker leaves zero orphaned processes and records signal exit
- **WHEN** `lotan worker` running under `network = "isolated"` receives `SIGTERM` while the agent is active
- **THEN** both `pasta` and `bwrap` (plus the inner agent PID namespace) terminate cleanly with zero orphaned processes and `worker.finished` records `exit_code: -15`
