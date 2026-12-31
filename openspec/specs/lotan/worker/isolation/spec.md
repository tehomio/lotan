# lotan/worker/isolation Specification

## Purpose
Worker environment scrubbing, OS sandbox confinement (`bwrap`/Seatbelt/`pasta`), process-group termination, private home root, Git escape hardening, proxy-only network relay, worktree copy containment, artifact stripping, and lease-bound Vault probe IPC.

## Requirements
### Requirement: Worker environment scrubbing

`worker.Run` SHALL scrub inherited env per `[worker.env_policy]` (`mode = "scrub"` baseline + `allow` minus `deny`; `mode = "inherit"` minus `deny`), including `CARGO_TARGET_DIR` in the scrub baseline without forcing it when unset. Safe configured `CARGO_TARGET_DIR` paths SHALL be bound read-write in OS sandboxes. Local `[worker.env]` keys SHALL NOT match `env_policy.deny`, provider `harnessEnv` SHALL win over `[worker.env]`, and local `[release] mode = "command"` probes SHALL scrub env identically.

#### Scenario: Sensitive ambient credentials are stripped by default

- **WHEN** the parent environment contains `AWS_SECRET_ACCESS_KEY`, `VAULT_TOKEN`, `SSH_AUTH_SOCK`, and `HTTPS_PROXY` and `[worker.env_policy]` uses default `mode = "scrub"`
- **THEN** the spawned worker receives `HTTPS_PROXY` and does NOT receive `AWS_SECRET_ACCESS_KEY`, `VAULT_TOKEN`, or `SSH_AUTH_SOCK`

#### Scenario: Explicit deny overrides allow

- **WHEN** `allow = ["AWS_*"]` and `deny = ["AWS_SECRET_ACCESS_KEY"]`
- **THEN** `AWS_REGION` reaches the worker while `AWS_SECRET_ACCESS_KEY` is stripped

#### Scenario: Provider `harnessEnv` wins over colliding local `[worker.env]`

- **WHEN** local `[worker.env]` sets `AWS_REGION = "us-west-2"` and the active provider binding in `~/.lotan/overlay/tiers.toml` sets `region = "eu-west-1"`
- **THEN** `workerExtraEnv` exports `AWS_REGION=eu-west-1` to the worker

#### Scenario: Local command-mode release probe runs with scrubbed environment

- **WHEN** `~/.lotan/overlay/repos/<key>/lifecycle.toml` (`0600`) configures `[release] mode = "command"` and `command = "probe"`, the host environment holds `AWS_SECRET_ACCESS_KEY=secret`, and `[worker.env_policy]` uses default `mode = "scrub"`
- **THEN** `epiccloseout` runs `sh -c probe` with the five `LOTAN_*` variables and baseline scrubbed env, without `AWS_SECRET_ACCESS_KEY`

#### Scenario: `CARGO_TARGET_DIR` passes through scrub baseline and binds RW in sandbox when safe

- **WHEN** the parent environment or local `[worker.env]` sets `CARGO_TARGET_DIR=/var/tmp/cargo-shared` under default `mode = "scrub"` and `[worker.sandbox]` is enabled
- **THEN** the spawned worker receives `CARGO_TARGET_DIR=/var/tmp/cargo-shared` and the OS sandbox (`bwrap` or `sandbox-exec`) grants read-write access to `/var/tmp/cargo-shared`

#### Scenario: Unsafe `CARGO_TARGET_DIR` is never auto-bound into the sandbox

- **WHEN** `CARGO_TARGET_DIR` resolves to `~/.lotan/target`, `~/.shachar/target`, `~/.ssh`, `~`, or `/`
- **THEN** the OS sandbox does NOT add that path to its writable bind set

#### Scenario: Unset `CARGO_TARGET_DIR` leaves parallel builds lock-free

- **WHEN** `CARGO_TARGET_DIR` is unset in the parent environment and local `[worker.env]`
- **THEN** `worker.Run` does not inject `CARGO_TARGET_DIR` and each worker builds in its own worktree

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

### Requirement: Dynamic gate-aware `{grants}` and gate-aware reaping
The scheduler SHALL render `{grants}` from the run's resolved `lifecycle.toml` `terminal_gate` (preserving byte-identical `config.GrantsSentence` for `merged-pr` and forbidding merge for `ready-pr`, `draft-pr`, and `commit`). When `reap.require_pr_merged` is enabled, reaping SHALL enforce the completion condition matching the run's resolved `terminal_gate` rather than requiring a merged PR for non-merge gates.

#### Scenario: Ready-PR gate forbids merge in `{grants}` and allows reaping on open non-draft PR
- **WHEN** `lifecycle.toml` sets `terminal_gate.default = "ready-pr"` and `reap.require_pr_merged = true`
- **THEN** the spawned worker's `{grants}` instructs it to mark the PR ready and NOT merge it, and reaping succeeds once the bead closes with an open non-draft PR whose CI is not failing

### Requirement: Local `worktree.copy_paths` enforces source containment inside the repository root
When copying local `[worktree] copy_paths` entries into a fresh worktree, `worktrees.Ensure` SHALL confine source reads to the resolved repository root (using kernel-enforced `os.OpenRoot`) in addition to enforcing target containment inside the worktree. Any leaf or intermediate source symlink resolving outside the repository root, or any dangling source symlink, SHALL fail closed with a configuration error and tear down the fresh worktree without copying host files.

#### Scenario: Escaping source symlink is refused without copying host file
- **WHEN** local `[worktree] copy_paths = [".env"]` and `<repoRoot>/.env` is a symlink to `/etc/hosts` (or `<repoRoot>/secrets` is a symlink to a directory outside `repoRoot`)
- **THEN** `worktrees.Ensure` fails closed with a configuration error naming the escaping source entry, copies nothing, and tears down the fresh worktree

#### Scenario: In-repo source symlink remains supported
- **WHEN** local `[worktree] copy_paths = ["link/.vault_pass"]` and `<repoRoot>/link` is a symlink to a directory inside `repoRoot`
- **THEN** `copyIn` copies the regular file normally and preserves existing ignore-guard enforcement

### Requirement: Private home root and expanded credential confinement
`bwrap` and `sandbox-exec` SHALL deny `~/.lotan` by default, re-exposing only this run's `StateRunDir`/`SchedulerRunDir` (RW), `user-assets/`/`rendered/` and allowed user overlay roots (RO), externalized `tracker/`/`openspec/` (RW), and `usage.json` (RO), with `0700` ancestors on `bwrap`. Both SHALL mask expanded `$HOME`/`$XDG_CONFIG_HOME` creds, histories, and non-active harness auth with symlink resolution; `allow_credential_paths` applies RO after masks and NEVER unmasks `server.token`.

#### Scenario: Private `~/.lotan` secrets are isolated while run journals and user-scope roots remain usable
- **WHEN** a worker runs under `bwrap` or `sandbox-exec` with `~/.lotan/server.token`, `~/.lotan/config.toml`, and sibling runs present
- **THEN** the sandbox denies reading `~/.lotan/server.token`, `~/.lotan/config.toml`, and sibling run directories, while allowing RW access to `StateRunDir` and `<StateDir>/runs/_scheduler` (with `0700` intermediate dirs on `bwrap`) and RO access to `usage.json` and `user-assets/`/`rendered/`

#### Scenario: `allow_credential_paths` grants read-only opt-in without unmasking `server.token`
- **WHEN** local config sets `allow_credential_paths = ["~/.aws", "~/.config/lotan/otlp.env"]`
- **THEN** `~/.aws` and `~/.config/lotan/otlp.env` are readable and NOT writable inside the sandbox even if `extra_rw_paths` names `~`, while any entry naming or enclosing `~/.lotan/server.token` or `[server] token_file` (directly or via symlink) is refused before spawn

#### Scenario: Seatbelt resolves symlinks and denies writes on `sensitiveHome`
- **WHEN** `sandbox-exec` generates a profile on a host where `$HOME` or `~/.aws` passes through a symlink and `extra_rw_paths` includes `~`
- **THEN** the generated SBPL profile denies both `file-read*` and `file-write*` on both the lexical and symlink-resolved paths of every `sensitiveHome` entry

### Requirement: In-sandbox Git escape hardening
`bwrap` and `sandbox-exec` SHALL deny writes inside the sandbox to `<GitCommonDir>/hooks`, `<GitCommonDir>/config`, `<GitCommonDir>/info`, `<GitCommonDir>/modules`, `<GitCommonDir>/worktrees/<name>/config.worktree`, and linked-worktree `<WorktreeDir>/.git` without mutating host `<GitCommonDir>`. When `<WorktreeDir>/.git` is a main-checkout directory it SHALL remain writable while its protected subpaths stay read-only; a symlinked `<WorktreeDir>/.git` SHALL fail closed.

#### Scenario: In-sandbox `.git` escape paths are read-only while commits keep working
- **WHEN** a sandboxed worker runs in a linked worktree
- **THEN** `<GitCommonDir>/{hooks,config,info,modules}`, `<GitCommonDir>/worktrees/<name>/config.worktree`, and `<WorktreeDir>/.git` reject writes inside the sandbox while `<GitCommonDir>` objects/refs and `<WorktreeDir>` remain writable; in a main checkout where `<WorktreeDir>/.git` is a directory, `.git` itself stays writable while `hooks`, `config`, `info`, and `modules` are protected

### Requirement: Cross-platform proxy-only sandbox network relay
Under `network = "proxy-only"`, `lotan worker` SHALL run an in-process Go proxy relay to a required upstream proxy (`[worker.sandbox] proxy` or `HTTPS_PROXY`/`HTTP_PROXY`), failing closed if absent or targeting `lotan-server`. Linux (`bwrap --unshare-net`) SHALL bridge `127.0.0.1:<port>` via a `0700` UDS and `_sandbox-proxy-bridge`; macOS (`sandbox-exec`) SHALL allow only `localhost:<port>`, rewriting proxy env vars and clearing `NO_PROXY`.

#### Scenario: Cross-platform `network = "proxy-only"` relays to upstream proxy and blocks local `lotan-server`
- **WHEN** `[worker.sandbox] network = "proxy-only"` runs on Linux (`bwrap`) or macOS (`sandbox-exec`) with `HTTPS_PROXY=http://proxy.corp:8080`
- **THEN** Linux launches `bwrap --unshare-net` with a `0700` UDS bind and `lotan _sandbox-proxy-bridge` relaying `127.0.0.1:<ephemeral>` to `proxy.corp:8080`, macOS restricts Seatbelt outbound network strictly to `localhost:<ephemeral>` (not `localhost:*`), both clear `NO_PROXY`/`no_proxy`, and configuring an upstream targeting local `lotan-server` (`127.0.0.1:7420`) or omitting all upstream proxy settings fails closed

### Requirement: Worker environment variable contract (`LOTAN_*`) and scrubbing baseline
Worker panes SHALL receive canonical `LOTAN_*` environment variables (run/repo/spawn/journal/nonce/persona/budget/OTLP/git/headless/PR) and `{grants}` text naming `lotan ask` and `$LOTAN_REPO`. Legacy `TEVEL_SCHEDULER_*` and `SHACHAR_*` variables SHALL NOT be exported, and the scrub baseline SHALL keep `LOTAN_CA_BUNDLE`.

#### Scenario: Worker exports only `LOTAN_*`
- **WHEN** the scheduler launches a worker pane for run `r1`
- **THEN** the worker child environment contains `LOTAN_RUN=r1` and does NOT set `TEVEL_SCHEDULER_RUN` or any `SHACHAR_*` variable

### Requirement: Recursive stripping of gitignored worktree build artifacts

When `[worktree] strip_artifacts_enabled` is true, Lotan SHALL recursively strip nested directories matching `[worktree] artifact_dirs` from non-active linked worktrees (parked, dead-worker, or grace-period). Stripping SHALL never touch the primary checkout, active unparked runs, in-use process cwds, or symlinks, and SHALL delete a matched directory only after verifying both `git check-ignore -q -- ./<rel>` (exit `0`) and empty `git ls-files -z -- ./<rel>`.

#### Scenario: Nested gitignored Rust and Node build directories are stripped from an idle worktree

- **WHEN** a parked or grace-period linked worktree contains gitignored `rust/target/` and `internal/hubui/web/node_modules/` with no tracked files inside them
- **THEN** artifact stripping removes both nested directories and leaves all tracked and untracked source files intact

#### Scenario: Tracked or non-ignored files inside a matching directory name are preserved

- **WHEN** an idle worktree contains a directory named `build/` that is not gitignored, or a gitignored `dist/` directory containing a force-added tracked file `dist/keep.txt`
- **THEN** artifact stripping skips the directory and leaves every tracked and non-ignored file untouched

#### Scenario: Symlinked artifact directory is never followed or deleted outside the worktree

- **WHEN** an idle worktree contains a symlink named `target` pointing to a directory outside the worktree
- **THEN** artifact stripping skips the symlink and leaves the external target directory untouched

### Requirement: Per-runner Linux network namespace isolation via `pasta`
Under `network = "isolated"`, Linux `bwrap` SHALL wrap `bwrap` (omitting `--unshare-net`) in `pasta --quiet --config-net -t none -u none -T <none|ports> -U none --no-map-gw`. It SHALL auto-forward loopback `[tracker] server_port`, merge local-only `allow_host_ports`, and ALWAYS refuse the local `lotan-server` port. Loopback `/etc/resolv.conf` nameservers SHALL be forwarded via `pasta --dns-forward` and a read-only temp `/etc/resolv.conf` bind.

#### Scenario: Parallel isolated runners bind the same loopback port without colliding
- **WHEN** two Linux workers run concurrently under `backend = "bwrap"` and `network = "isolated"` and each binds `127.0.0.1:4173`
- **THEN** both binds succeed simultaneously, host loopback listeners (including `< 32768` and gateway-mapped addresses) are unreachable by default, and outbound TCP/UDP/DNS traffic works

#### Scenario: Loopback tracker and explicit `allow_host_ports` bridge selectively while refusing `lotan-server`
- **WHEN** `network = "isolated"` runs with a loopback `[tracker] server_port = 3307` and `allow_host_ports = [4318]`
- **THEN** `pasta` forwards only TCP ports `3307,4318` (`-T 3307,4318 -U none`), while adding the configured local `lotan-server` port (e.g. `7420`) to `allow_host_ports` fails closed before spawn

#### Scenario: Loopback `/etc/resolv.conf` (`systemd-resolved`) is bridged transparently
- **WHEN** host `/etc/resolv.conf` lists `nameserver 127.0.0.53` and a worker starts under `network = "isolated"`
- **THEN** `pasta` receives `--dns-forward 169.254.0.53`, `bwrap` read-only binds a generated `resolv.conf` naming `169.254.0.53` (preserving `search`/`options`), and `Cleanup` removes the temp file after exit

### Requirement: Process-group termination for wrapped network-isolated sandboxes
When a sandbox wrapper sets `WrapResult.ProcessGroup = true` (Linux `pasta` wrapping `bwrap`), `worker.Run` SHALL launch the child in its own process group (`Setpgid: true`), deliver `SIGINT`/`SIGTERM`/`SIGHUP` to `-pgid` (including in the post-Start catch-up window), and journal `-int(signal)` on `worker.finished` when a signalled wrapper exits `0` or `128+signal`.

#### Scenario: Reaping a `pasta`-wrapped worker leaves zero orphaned processes and records signal exit
- **WHEN** `lotan worker` running under `network = "isolated"` receives `SIGTERM` while the agent is active
- **THEN** both `pasta` and `bwrap` (plus the inner agent PID namespace) terminate cleanly with zero orphaned processes and `worker.finished` records `exit_code: -15`

### Requirement: Lease-bound run-directory Vault probe IPC for sandboxed worker panes

For hub-leased runs (`$LOTAN_HUB_LEASE`), the worker `StateRunDir` SHALL carry atomic `0600` IPC files (`vault-probe-req-<id>.json` / `vault-probe-resp-<id>.json`, max 16 KiB) bridged by host `lotan loop` over `HubService.Connect` without exposing `lotan-server`, hub tokens, or Vault seed tokens to sandboxes. The host relay SHALL verify `lease_id` matches the directory's held lease, stamp `fencing_token`, and clean up leftover files via `RemoveRunVaultFiles`.

#### Scenario: Sandboxed worker probes Vault via run-dir IPC without network access to `lotan-server`

- **WHEN** a hub-leased worker running inside an isolated OS sandbox invokes `lotan vault probe`
- **THEN** it writes `vault-probe-req-<id>.json` atomically into its own `StateRunDir`, the host `lotan loop` claims it, stamps the lease's `fencing_token`, relays `VaultProbeRequest` over `Connect`, writes `vault-probe-resp-<id>.json` atomically, and both files are removed after delivery (or cleaned up on run archival)
- **AND** a request whose `lease_id` does not match the run directory's held lease is refused by the host without contacting `lotan-server`

### Requirement: First-class Agy OS sandbox confinement on bwrap and Seatbelt
Under `[worker.sandbox]` with an `"agy"` worker, `bwrap` and `sandbox-exec` SHALL deny host `~/.gemini` by default, mount an isolated RW `app-data-dir` under `<StateRunDir>`, stage only allowlisted credentials, runtime files, and `plugins/lotan` read-only without copying secrets, expose `~/.pi/agent/auth.json` RO only when `"pi"` is in `[antigravity] claude_review_order`, and preserve `isolated` and `proxy-only` networking. Non-`agy` harnesses SHALL mask all of `~/.gemini`.

#### Scenario: Sandboxed Agy worker accesses staged credentials and isolated state while host `~/.gemini` secrets stay hidden
- **WHEN** a worker with `[worker] harness = "agy"` runs under `bwrap` or `sandbox-exec`
- **THEN** host `~/.gemini/antigravity-cli/{conversations,mcp_oauth_tokens.json,daemon}` and `~/.gemini/config/mcp_config.json` are unreadable, staged `antigravity-oauth-token-unified` and `plugins/lotan` are readable and reject writes (`EROFS`/`EPERM`), per-run `app-data-dir` writes succeed inside `<StateRunDir>`, and zero OAuth token bytes are copied into `StateRunDir`

#### Scenario: Non-Agy harness keeps `~/.gemini` completely masked
- **WHEN** a worker with `[worker] harness = "pi"` or `"claude"` runs under `bwrap` or `sandbox-exec`
- **THEN** every path under `~/.gemini` remains unreadable and unwritable
