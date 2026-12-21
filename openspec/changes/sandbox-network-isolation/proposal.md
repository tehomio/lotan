# Proposal: Per-Runner Sandbox Network Isolation (`sandbox-network-isolation`)

## Problem

When multiple sandboxed Lotan worker panes run in parallel on the same Linux workstation under `[worker.sandbox] network = "full"` (`bwrap` without `--unshare-net`), every runner shares the host network namespace and loopback port space (`127.0.0.1`). Any workflow, test suite, or UX verification that binds a fixed port collides across concurrent runners:

- `mise run hubui:verify` (`internal/hubui/web/playwright.config.ts:9,43`) hardcodes `127.0.0.1:4173 --strictPort`, causing immediate `EADDRINUSE` failures when two runners verify UI concurrently.
- Application dev servers, web e2e suites, and integration fixtures binding fixed localhost ports (`3000`, `4173`, `5173`, `8000`, `8080`, `5432`, etc.) cannot run in parallel across worktrees.
- Sharing the host network namespace also leaves host loopback services (including `lotan-server` on `127.0.0.1:7420`) reachable from inside `network = "full"` workers.

`bwrap --unshare-net` alone isolates loopback ports but severs all outbound networking (making it usable only for `network = "none"` and `network = "proxy-only"`). Meanwhile, Linux rootless `pasta` (from `passt`) provides a kernel network namespace per runner with isolated loopback AND full outbound TCP/UDP/ICMP/DNS without root or `CAP_NET_ADMIN` — and live probing uncovered three mandatory engineering guards (`-t none -u none -T none -U none --no-map-gw`, `--dns-forward 169.254.0.53` + synthetic `/etc/resolv.conf` for `systemd-resolved`, and process-group `SIGTERM` reaping so `pasta` cannot orphan `bwrap`).

## Scope

### In scope

- New `[worker.sandbox] network = "isolated"` posture alongside `"full"`, `"proxy-only"`, and `"none"` (built-in default remains `"full"`).
- Local-only `[worker.sandbox] allow_host_ports` (validated `1..65535`, refusing the configured local `lotan-server` port) plus automatic loopback forwarding of `[tracker] server_port` when `[tracker] shape = "server"` targets loopback (never forwarding `lotan-server`).
- Linux `bwrap` backend wrapping `bwrap` inside `pasta` (`--quiet --config-net --no-pidns -t none -u none -T <none|ports> -U none --no-map-gw`) with transparent loopback-DNS forwarding (`--dns-forward` + temp `/etc/resolv.conf` RO bind when host `/etc/resolv.conf` names a loopback resolver).
- Process-group termination (`Setpgid: true` + `-pgid` signalling) and signal-exit accounting in `worker.Run` so reaping a `pasta`-wrapped sandbox never orphans `bwrap` or the agent and still journals the negative signal exit code.
- Fail-closed behavior on macOS (`sandbox-exec`) when `network = "isolated"` is requested, and fail-closed `ValidateHost` / `lotan verify` checks for missing `pasta`, macOS `sandbox-exec`, or forbidden `allow_host_ports`.
- `lotan init --stealth` selecting `[worker.sandbox] network = "isolated"` on Linux when both `bwrap` and `pasta` are installed (fixing multi-key insertion under a new TOML table header in `writeStealthConfig`).
- Tier-1 and Tier-2 live integration coverage (`IT-TRUST-02`, `IT-TRUST-04`, `IT-LIVE-03`, and installing `passt` in `nightly_go_it_live`), plus sandbox documentation updates.

### Out of scope

- Native macOS per-runner port-namespace isolation (Darwin/XNU has no kernel network namespaces; VM-based macOS backends remain future work or operator `backend = "command"`).
- Changing the built-in default `[worker.sandbox] backend = "none"` or `network = "full"` for existing configs.
- `slirp4netns`, rooted `veth`/bridge, or container-runtime backends.
- Exposing runner-bound ports back onto the host (`-t` stays strictly `none`).

## Settled decisions

1. **Config posture:** Add `[worker.sandbox] network = "isolated"` alongside `"full"`, `"proxy-only"`, and `"none"`.
2. **Host-loopback port access:** Strict deny-all by default (`-t none -u none -T none -U none --no-map-gw`), auto-forwarding `[tracker] server_port` when `shape = "server"` targets loopback, plus opt-in local-only `[worker.sandbox] allow_host_ports` (always refusing the configured `lotan-server` port).
3. **macOS behavior:** Fail closed with a config error (`errs.Configf`) when `network = "isolated"` is selected on `sandbox-exec` (consistent with `THE ONE RULE`).
4. **Defaults:** Keep `DefaultSandbox().Network = "full"` for backwards compatibility; have `lotan init --stealth` select `network = "isolated"` on Linux when both `bwrap` and `pasta` are installed.
5. **Loopback DNS & process-group reap:** Transparently detect loopback nameservers in `/etc/resolv.conf` and wire `pasta --dns-forward 169.254.0.53` + synthetic read-only `/etc/resolv.conf` bind in `bwrap`; use process-group termination (`Setpgid: true` + `-pgid` signalling) and accurate signal-exit accounting in `worker.Run`.

## Affected Capabilities

- `lotan/configuration` (`openspec/specs/lotan/configuration/spec.md`) — `network = "isolated"` and local-only `allow_host_ports` schema/validation and `lotan config` JSON rendering.
- `lotan/worker` (`openspec/specs/lotan/worker/spec.md`) — Linux `pasta`+`bwrap` network isolation, loopback DNS forwarding, selective host-port bridging with `lotan-server` refusal, macOS fail-closed posture, and process-group reap.
- `lotan/cli` (`openspec/specs/lotan/cli/spec.md`) — `lotan init --stealth` recording `network = "isolated"` on Linux when `bwrap` + `pasta` exist, and `lotan verify` host checks for `isolated`.
- `lotan/journal` — No spec delta required (`worker.sandbox` already records `network` as a string without enumerating posture literals).
- `openspec/specs/lotan/README.md` — Archive-time capability delta notes.

## Live evidence

Verified read-only on `openSUSE Tumbleweed` (Linux `7.3.8-1-default`, x86_64, `max_user_namespaces = 255448`, `bubblewrap 0.13.1`, `pasta 20261002.cba3570-1.2`):

- **Simultaneous same-port bind & outbound DNS:** Two concurrent `pasta --quiet --config-net -- bwrap --die-with-parent --unshare-pid --unshare-ipc --unshare-uts --new-session ...` instances both bound `127.0.0.1:18991` simultaneously (`rc=0`, `BOUND`) and resolved `github.com` (`rc=0`). Wrapping inside `systemd-run --user --scope` succeeded (`OK_IN_SCOPE`); exit code `42` propagated verbatim; zero leftover `pasta` daemons remained after exit; filesystem UDS sockets (`HC_TERMINAL_SOCKET` / `SSH_AUTH_SOCK` class) connected across `CLONE_NEWNET` (`UDS_ACROSS_NETNS_OK`).
- **Unsafe `pasta` defaults proven:** With a host listener on `127.0.0.1:18993` (`< 32768`), default `pasta` (`-T auto`) leaked host port `18993` into the sandbox and caused `bind('127.0.0.1', 18993)` to fail with `EADDRINUSE`; without `--no-map-gw`, connecting to gateway `192.168.1.1:<host-port>` reached host loopback. Passing `-t none -u none -T none -U none --no-map-gw` blocked both and allowed binding `18993` inside the sandbox; passing `-T <port>` forwarded only that exact host loopback port.
- **Loopback DNS gotcha proven:** `pasta --dns-forward 127.0.0.53` failed (`Invalid DNS forwarding address: 127.0.0.53`), whereas `pasta --dns-forward 169.254.0.53` + `bwrap --ro-bind <tmp-resolv> /etc/resolv.conf` (`nameserver 169.254.0.53`) resolved `github.com` (`rc=0`).
- **Process-group reap gotcha proven:** Podman-style `pasta <bwrap-child-pid>` attach failed unprivileged (`Operation not permitted`). In command mode (`pasta ... -- bwrap ...`), sending `SIGTERM` to `pasta`'s PID caused `pasta` to exit `0` and **orphan** `bwrap` + its child (reparented to `systemd --user`). Sending `SIGTERM` to `-pgid` (`start_new_session=True`) terminated both `pasta` and `bwrap` (with `--die-with-parent` cleaning the inner PID namespace) leaving zero stray processes (`rc=0`); killing `bwrap` directly caused `pasta` to exit `143`.

## Blast Radius & Rollback Summary

- **Zero regression for existing users:** Built-in `[worker.sandbox]` defaults remain `backend = "none"`, `network = "full"`, `allow_host_ports = []`. Existing configs using `full`, `proxy-only`, or `none` see no behavioral change.
- **Opt-in & new stealth Linux users:** Operators enabling `network = "isolated"` (or running `lotan init --stealth` on Linux hosts with `bwrap` + `pasta`) gain isolated loopback ports and default-deny host-loopback access. Local external Dolt servers are auto-bridged; other host-loopback services (local OTLP `4318`, local Postgres `5432`, local Ollama/Vault/MCP) require explicit `allow_host_ports`.
- **Reversibility:** Pure runtime/config behavior with zero state migrations. Roll back per repo by setting `network = "full"` in `~/.lotan/repos/<key>/config.toml`, or by reverting the release binary.
