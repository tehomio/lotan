# Design: Per-Runner Sandbox Network Isolation (`sandbox-network-isolation`)

## 1. Grounding & Code Anchors

| Surface | Existing Implementation | Change Needed |
|---|---|---|
| Sandbox config schema & trust | `internal/config/enterprise.go:53-72, 173-204, 316-365`; `internal/cli/config_cmd.go:545-553, 735-743` | Allow `network = "isolated"`; add local-only `allow_host_ports` (`[]int`, range `1..65535`); project `allow_host_ports` (non-nil `[]`) in `lotan config` JSON and goldens. |
| Sandbox contract & host check | `internal/sandbox/sandbox.go:53-57, 73-195, 233-267, 646-652` | Add `NetworkIsolated = "isolated"`, `Spec.AllowHostPorts`, `Spec.TrackerHostPort`, `WrapResult.ProcessGroup`, `Host.ReadFile`; extend `ValidateHost` for `pasta` binary check (Linux), macOS fail-closed, and `lotan-server` port refusal. |
| Linux `bwrap` + `pasta` wrapper | `internal/sandbox/bwrap.go:39-145`; new `internal/sandbox/pasta.go` | Under `network = "isolated"`, wrap `bwrap` (without `--unshare-net`) in `pasta --quiet --config-net -t none -u none -T <none|ports> -U none --no-map-gw`, wire loopback-DNS forwarding (`--dns-forward` + temp `/etc/resolv.conf` RO bind), and set `WrapResult.ProcessGroup = true`. |
| macOS `sandbox-exec` backend | `internal/sandbox/seatbelt.go:34-48` | Fail closed with `errs.Configf` on `network = "isolated"`; refuse `allow_host_ports` targeting local `lotan-server`. |
| Worker launch & signal reap | `internal/worker/worker.go:460-530, 585-635, 697-711, 999-1065` | Apply `AllowHostPorts` in `wrapSandbox`; set `SysProcAttr{Setpgid: true}` when `wrapped.ProcessGroup` is true; signal `-pgid` in `terminating` and catch-up window; reconcile signal-exit code (`-int(termSig)`) when `pasta` catches `SIGTERM` and exits `0`/`128+sig`. |
| Worker CLI & stealth onboarding | `internal/cli/worker_cmd.go:278-311`; `internal/install/stealth.go:40-75, 165-190, 265-330`; `internal/cli/init_stealth.go:35-135`; `internal/cli/verify_cmd.go:174-190` | Populate `Spec.AllowHostPorts` and loopback `Spec.TrackerHostPort` in `workerSandboxSpec`; have `InstallStealth` write `network = "isolated"` alongside `backend = "auto"` on Linux when `pasta` is present (fixing multi-key insertion under a newly appended `[worker.sandbox]` header); surface `sandbox_network` in `init --stealth`. |
| Integration suites & nightly CI | `internal/itest/seam_trust_test.go:187-215, 700-795`; `internal/itest/live/seam_sandbox_live_test.go:123-244`; `.github/workflows/nightly_tests.yml:128-135`; `docs/testing.md:67-95` | Extend `IT-TRUST-02`, `IT-TRUST-04`, and `IT-LIVE-03`; install `passt` in `nightly_go_it_live`. |

---

## 2. Architectural Design

### 2.1 Process & Namespace Composition (`pasta` wrapping `bwrap`)

Live host probing proved that Podman-style `pasta <bwrap-child-pid>` attach fails unprivileged (`Operation not permitted` / `netns dir open: Permission denied`) because `bwrap` marks itself non-dumpable (`PR_SET_DUMPABLE(0)`). Conversely, `pasta` spawning `bwrap` works unprivileged, nests cleanly inside `systemd-run --user --scope`, preserves every `bwrap` confinement mount/namespace flag, and isolates loopback ports across parallel workers.

Execution layering on Linux under `network = "isolated"`:

```text
lotan worker
  └─ [systemd-run --user --scope ...]           # Layer 2 memory cgroup (internal/limits)
       └─ pasta --quiet --config-net            # PGID leader (Setpgid: true), creates userns + netns
            -t none -u none                     # NEVER publish runner ports to host
            -T <none | p1,p2,...> -U none       # Deny host loopback by default; allowlist TCP only
            --no-map-gw                         # NEVER map gateway IP to host 127.0.0.1
            [--dns-forward <addr>]
            --
            bwrap --die-with-parent             # Stays in pasta's PGID; kills inner pidns on exit
              --unshare-pid --unshare-ipc --unshare-uts --new-session
              --ro-bind / /
              [--ro-bind <tmp-resolv> /etc/resolv.conf]
              --dev /dev --proc /proc --tmpfs /tmp
              ... (exact existing bwrap mounts, masks, .git & server.token protections) ...
              -- <agent-argv...>
```

**Why `bwrap` omits `--unshare-net` under `network = "isolated"`:** `pasta` creates the isolated network namespace and configures its loopback (`lo`) and tap interface (`--config-net`). Passing `--unshare-net` to `bwrap` would discard `pasta`'s namespace and drop all outbound connectivity. All other `bwrap` flags (`--die-with-parent`, `--unshare-pid`, `--unshare-ipc`, `--unshare-uts`, `--new-session`) remain unconditional per `openspec/specs/lotan/worker/spec.md#Pluggable OS sandbox wrapper`.

**Why `--no-pidns` and `--dns-host` are omitted (distro portability):** Older Linux distribution `passt` packages — notably Ubuntu 24.04 (`0.0~git20240220`, used by `ubuntu-latest` / `nightly_go_it_live`) and Debian 12 — do not recognize `--no-pidns` or `--dns-host` and exit non-zero if passed. Sticking to baseline portable flags (`--quiet`, `--config-net`, `-t`, `-u`, `-T`, `-U`, `--no-map-gw`, `--dns-forward`) works identically across Ubuntu 24.04+, Debian 12+, Fedora, and openSUSE Tumbleweed; verified live that `pasta --quiet --config-net ... -- bwrap --unshare-pid ...` exits `0` with inner `PID=2` and `--dns-forward` automatically forwards to the first matching-family nameserver in host `/etc/resolv.conf`.

**Why `-t none -u none -T none -U none --no-map-gw` are mandatory:**
- `pasta` defaults `-t`/`-u` to `auto` (exposing runner ports on the host, causing cross-runner host collisions).
- `pasta` defaults `-T`/`-U` to `auto` (exposing host ports `< 32768` inside the runner, leaking `lotan-server:7420` and causing `EADDRINUSE` when a runner binds a port also bound on the host).
- `pasta` defaults `--map-host-loopback` to the default gateway IP (letting a runner reach host `127.0.0.1:7420` via the gateway IP). `--no-map-gw` closes this bypass completely.

---

### 2.2 Host-Loopback Port Policy & `lotan-server` Guard (`internal/sandbox/pasta.go`)

1. **Config schema (`internal/config/enterprise.go`):**
   - `config.Sandbox` adds `AllowHostPorts []int` (`toml:"allow_host_ports"`), default `[]int{}` (non-nil empty slice).
   - `validateSandbox` accepts `"isolated"` in `oneOf("worker.sandbox.network", section.Network, "full", "isolated", "none", "proxy-only")` and refuses any `AllowHostPorts` element `< 1` or `> 65535`.
   - `[worker.sandbox]` is already absent from `committableKeys`, so committed `.agents/lotan.toml` setting `worker.sandbox.allow_host_ports` or `worker.sandbox.network = "isolated"` is automatically refused before decode.
   - `internal/cli/config_cmd.go` adds `AllowHostPorts []int` (`json:"allow_host_ports"`) using a `nonNilInts` helper so `lotan config` always emits `[]` rather than `null`.
2. **Local `lotan-server` port refusal (`localServerPort`):**
   - Parse `serverAddr` (default `config.DefaultServerAddress` = `127.0.0.1:7420`) with `net.SplitHostPort`.
   - If unparseable, fail closed (`errs.Configf`).
   - If host is loopback or wildcard (`isLocalHost(host)` — already defined in `internal/sandbox/proxy.go:146`), record `hubPort`.
   - Any explicit `AllowHostPorts` entry equal to `hubPort` is **refused** with `errs.Configf` (enforced in both `ValidateHost` and `Wrap` on every non-`none` backend, matching `allow_credential_paths` and `proxy` validation).
3. **Automatic loopback tracker forwarding:**
   - In `internal/cli/worker_cmd.go:workerSandboxSpec`, read `id, ok := cfg.Tracker.Identity()`. When `ok && id.Shape == config.TrackerShapeServer && id.ServerPort > 0 && isLoopbackHost(id.ServerHost)` (`localhost`, `127.0.0.1`, `::1`, or any loopback IP), set `spec.TrackerHostPort = id.ServerPort`.
   - When `pasta` builds its `-T` argument: merge `spec.AllowHostPorts` and `spec.TrackerHostPort` (only if `spec.TrackerHostPort > 0 && spec.TrackerHostPort != hubPort` — if `TrackerHostPort == hubPort`, never forward it; refuse cleanly or skip so `lotan-server` is never exposed), deduplicate, and sort ascending.
   - Emit `-T none` when the merged list is empty, or `-T p1,p2,...` when non-empty. `-U` stays `none` (no UDP host-loopback forwarding; DNS uses `--dns-forward`).

---

### 2.3 Transparent Loopback DNS Forwarding (`systemd-resolved` Support)

On Linux desktops using `systemd-resolved` (Ubuntu, Fedora, Arch), `/etc/resolv.conf` contains `nameserver 127.0.0.53`, which is unreachable inside an isolated netns and rejected by `pasta --dns-forward 127.0.0.53`.

`resolvePastaDNS(host Host) (pastaArgs []string, resolvBindPath string, cleanup func(), err error)`:
1. Read `/etc/resolv.conf` via `host.ReadFile("/etc/resolv.conf")`. If unreadable (`ENOENT`/error), return empty args (no-op; let host resolver mount stand).
2. Scan lines (`strings.Fields` ignoring `#` / `;` comments) for `nameserver <ip>` entries. Classify each IP as loopback (`ip.IsLoopback()`) vs non-loopback, tracking whether IPv4 loopback (`hasV4Loop`) and/or IPv6 loopback (`hasV6Loop`) appear.
3. If **no** loopback nameserver is present (e.g. LAN resolvers like `192.168.2.8`): return empty args and no temp file (zero overhead).
4. If one or more loopback nameservers are present:
   - Choose synthetic non-loopback forwarding targets per present loopback address family (`pasta` automatically forwards `--dns-forward` traffic to the first matching-family host `/etc/resolv.conf` nameserver without needing `--dns-host`):
     - IPv4 loopback present → `--dns-forward 169.254.0.53`
     - IPv6 loopback present → `--dns-forward fd00::53`
   - Render a synthetic `resolv.conf` preserving all non-`nameserver` lines (`search`, `domain`, `options`, comments) and replacing loopback `nameserver` lines with the corresponding synthetic target (`169.254.0.53` / `fd00::53`, deduplicated), keeping any non-loopback `nameserver` lines intact.
   - Write to `os.CreateTemp(host.TempDir, "lotan-resolv-*.conf")` (`0644` or `0600` — same UID reads it inside `bwrap`), bind-mount via `--ro-bind <tmpPath> /etc/resolv.conf` immediately after `--ro-bind / /` in `bwrap`, and remove `<tmpPath>` in `WrapResult.Cleanup`.

---

### 2.4 Process-Group Termination & Signal-Exit Accounting (`internal/worker/worker.go`)

Live probing proved that sending `SIGTERM` to `pasta`'s PID alone causes `pasta` to exit `0` while orphaning `bwrap` and the agent.

1. **`WrapResult.ProcessGroup bool` (`internal/sandbox/sandbox.go`):** Set to `true` by `bwrap` when `pasta` wraps the command (`network == "isolated"`), `false` otherwise.
2. **Process-group launch (`internal/worker/worker.go`):**
   - When `wrapped.ProcessGroup` is true, set `cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}` before `cmd.Start()`.
   - Safe for terminal panes because `bwrap --new-session` already calls `setsid()`, detaching the agent from `/dev/tty`.
   - Compatible with `systemd-run --user --scope`: `systemd-run` moves itself into the scope and `exec`s `pasta` in the same PGID; outer `bwrap` stays in that PGID and `--die-with-parent` kills the entire inner PID namespace when outer `bwrap` dies.
3. **Signal forwarding & exit accounting (`terminating` & `waitStatusCode`):**
   - `terminating` tracks `pgid bool` and `firstSig syscall.Signal` (under `t.mu`).
   - On signal delivery (`SIGINT`, `SIGTERM`, `SIGHUP`), `terminating` records `firstSig` (if unset) and signals `syscall.Kill(-child.Pid, sig)` when `pgid` is true, else `child.Signal(sig)`. The synchronous catch-up window after `publish` uses the same helper (`signalChild(cmd.Process, wrapped.ProcessGroup, firstSig)`).
   - In `waitStatusCode(cmd, wrapped.ProcessGroup, term.signal())`:
     - If `ws.Signaled()` is true → `-int(ws.Signal())` (unchanged).
     - Else if `wrapped.ProcessGroup` is true AND `termSig != 0` AND (`ws.ExitStatus() == 0 || ws.ExitStatus() == 128+int(termSig)`) → `-int(termSig)` (so a reaped `pasta`-wrapped pane still journals `-15` on `worker.finished`, matching `internal/model` expectations rather than looking like a clean `exit 0`).
     - Else → `ws.ExitStatus()` (preserves natural exit codes like `0`, `1`, `42`).

---

### 2.5 `ValidateHost`, macOS Fail-Closed, and `lotan init --stealth`

1. **`sandbox.ValidateHost` (`internal/sandbox/sandbox.go`):**
   - Calls `Select(cfg, host)` and `requireNetwork(cfg.Network)`.
   - Validates `cfg.AllowHostPorts` against `serverAddr` (`validateHostPorts`) whenever `len(cfg.AllowHostPorts) > 0` (refusing `<1`, `>65535`, or local `lotan-server` port).
   - When `cfg.Network == NetworkIsolated`:
     - On `BackendSandboxExec`: return `errs.Configf("[worker.sandbox] sandbox-exec on macOS cannot provide network = \"isolated\" (Darwin has no per-process network namespaces); use network = \"full\", \"proxy-only\", \"none\", or a VM-backed backend = \"command\"")`.
     - On `BackendBwrap`: require `pasta` via `requireBinary(host, "pasta", BackendBwrap)`.
     - On `BackendCommand`: allowed (operator template owns its network).
   - `lotan verify` (`internal/cli/verify_cmd.go:186`) already delegates directly to `sandbox.ValidateHost`, so all three checks automatically surface as `refused [sandbox]: ...` (`ok: false`, exit `1`).
2. **`lotan init --stealth` (`internal/install/stealth.go`, `internal/cli/init_stealth.go`):**
   - After `sandbox.Select(config.Sandbox{Backend: "auto"}, o.SandboxHost)` succeeds with wrapper `w`:
     - If `w.Name() == sandbox.BackendBwrap` AND `sandbox.ValidateHost(config.Sandbox{Backend: "auto", Network: sandbox.NetworkIsolated}, "", "", nil, "", o.SandboxHost) == nil` (i.e. Linux with both `bwrap` and `pasta` on PATH) AND the existing config does NOT explicitly set `backend = "none"`, append `sandboxIsolatedKey = stealthKey{"worker.sandbox", "network", "\"isolated\""}` alongside `sandboxAutoKey` (skipping `network = "isolated"` when an existing config explicitly opted out via `backend = "none"`).
   - **Fix in `writeStealthConfig` (`internal/install/stealth.go:294-315`):** Track tables already present OR appended during the loop by matching the header regex `(?m)^[ \t]*\[<escaped>\][ \t]*(#.*)?(?:\r?\n|$)` against current `content` (rather than stale `md.IsDefined(table...)`), inserting a `\n` before the new key if the matched header sits at EOF without a trailing newline. This guarantees writing both `backend = "auto"` and `network = "isolated"` under a brand-new or EOF-terminated `[worker.sandbox]` section emits ONE valid `[worker.sandbox]` table.
   - Return both existing `backend` and existing `network` from `writeStealthConfig`; populate `StealthReport.SandboxNetwork` and `initStealthDocument.SandboxNetwork` (`json:"sandbox_network,omitempty"`), rendering `sandbox: [worker.sandbox] backend = "auto", network = "isolated"` (when set) in text output.

---

## 3. Load-Bearing Assumptions & Risks

1. **`pasta` supports baseline portable flags (`--quiet`, `--config-net`, `-t`/`-u`/`-T`/`-U`, `--no-map-gw`, `--dns-forward`):** Shipped across Ubuntu 24.04+, Debian 12+, Fedora 40+, and openSUSE Tumbleweed. We deliberately avoid newer flags (`--no-pidns`, `--dns-host`) absent from Ubuntu 24.04/Debian 12 `passt` packages. Any missing flag fails closed with non-zero exit (never silently running with host network).
2. **`nightly_go_it_live` container runs as root:** `pasta`'s `--runas` defaults to `nobody` when started as `root` (for the `pasta` daemon itself; the spawned child runs in the userns). Task `T3b` verifies `IT-LIVE-03` under `pasta` and adjusts `internal/sandbox/pasta.go` (e.g. `--runas`) only if container root probing reveals permission issues on `pasta` startup.
3. **Localhost services inside `isolated` workers:** Local Dolt servers (`[tracker] shape = "server"` on loopback) are auto-bridged. Operators using host-loopback OTLP (`4318`), host Postgres (`5432`), local Vault, Ollama, or localhost HTTP/SSE MCP opt in those specific ports via local-only `[worker.sandbox] allow_host_ports`. `lotan-server` is never reachable.

---

## 4. Testing Strategy (Aligned with `docs/testing.md`)

All unit and integration tests verify observable behavior through public APIs and live loopback sockets (no prose, config-inventory, or private-internal assertions):

- **Portable unit tests (run on every OS without `bwrap`/`pasta`):**
  - `internal/config`: `network = "isolated"` accepted; `allow_host_ports` valid/out-of-range (`0`, `65536`, `-1`) validation; committed `.agents/lotan.toml` refusal of `worker.sandbox.allow_host_ports` and `worker.sandbox.network`; `lotan config` JSON rendering & golden updates (`[]` not `null`).
  - `internal/sandbox`: `pasta` argv generation (`--quiet --config-net -t none -u none -T ... -U none --no-map-gw`, no `--unshare-net` on `bwrap`, `ProcessGroup: true`); unit-test `fakeHost` sets a deterministic non-loopback `ReadFile` stub by default so non-DNS `pasta` argv tests never depend on the runner host's `/etc/resolv.conf`, overriding `ReadFile` explicitly in loopback-DNS tests; `TrackerHostPort` auto-forwarding + `AllowHostPorts` merge/dedup/sort; refusal of `AllowHostPorts` matching `lotan-server` (loopback & wildcard); `resolvePastaDNS` via injected `Host.ReadFile` covering non-loopback (no-op), IPv4 `127.0.0.53` (`--dns-forward 169.254.0.53` + temp `resolv.conf` preserving `search`/`options` + cleanup), IPv6 `::1` (`fd00::53`), and dual-stack; macOS `sandbox-exec` fail-closed on `isolated`; missing `pasta` fail-closed in `Select`/`ValidateHost`/`Wrap`.
  - `internal/worker`: process-group termination test (a mock outer process that ignores or exits `0` on `SIGTERM` while spawning a child in its PGID proves `ProcessGroup: true` kills both with zero orphans and journals `-15` on `worker.finished`, while natural exit `42` still journals `42`).
  - `internal/install` & `internal/cli`: `InstallStealth` writing single `[worker.sandbox]` table with `backend = "auto"` + `network = "isolated"` on Linux with `bwrap`+`pasta`, `backend = "auto"` only when `pasta` is absent or on macOS, idempotency when user already set `network = "full"`; `workerSandboxSpec` populating `TrackerHostPort` for loopback Dolt vs `0` for remote/embedded; `verify` failing closed on missing `pasta`, macOS `isolated`, or `allow_host_ports` targeting `lotan-server`.
- **Live OS sandbox tests (`internal/sandbox/integration_test.go`, skipped cleanly when `bwrap` or `pasta` is absent):**
  - Two concurrent `bwrap.Wrap` (`network = "isolated"`) runs binding the same loopback port simultaneously, blocking a host `< 32768` listener by default, reaching an explicitly allowed host port, and cleaning up temp `resolv.conf`.

## IT Impact

- **update `IT-TRUST-04`** (`internal/itest/seam_trust_test.go`): bound to `Pluggable OS sandbox wrapper` (`MODIFIED`) and add `openspec/specs/lotan/configuration/spec.md#Sandbox isolated network posture and host-port allowlist`. Add legs proving compiled `lotan worker` under `network = "isolated"` fails closed when `pasta` is absent or `allow_host_ports` targets `lotan-server`, and invokes the `pasta` shim with `--quiet --config-net -t none -u none -T ... -U none --no-map-gw` (plus auto-forwarded loopback tracker port) when present.
- **update `IT-TRUST-02`** (`internal/itest/seam_trust_test.go`): bound to `Zero-commit stealth onboarding (\`lotan init --stealth\`)` (`MODIFIED`). Add `// itaudit:drift-reviewed=sandbox-network-isolation` and verify `init --stealth` writes `network = "isolated"` when both `bwrap` and `pasta` shims are on `PATH` (and omits `network` when `pasta` is absent).
- **update `IT-LIVE-03`** (`internal/itest/live/seam_sandbox_live_test.go` + `.github/workflows/nightly_tests.yml`): add a Linux `network = "isolated"` sub-journey exercising two concurrent real `lotan worker` processes under real `pasta` + `bwrap` binding the same loopback port simultaneously, verifying default host-loopback isolation (`< 32768`), selective `allow_host_ports` bridging, `lotan-server` port refusal, `worker.sandbox` event (`network: "isolated"`), and clean `SIGTERM` reaping with zero orphaned processes. Install `passt` in `nightly_go_it_live`.
- **retire:** none (no existing IT scenario is superseded).
