# shachar/worker Specification Delta

## MODIFIED Requirements

### Requirement: Pluggable OS sandbox wrapper
`worker.Run` SHALL support local-only `[worker.sandbox]` (`none`, `auto`, `sandbox-exec`, `bwrap`, or custom `command`) and fail closed if the requested sandbox binary, OS backend, or network posture cannot be provided. On Linux, `bwrap` SHALL unconditionally pass `--unshare-pid`, `--unshare-ipc`, `--unshare-uts`, and `--new-session`.

#### Scenario: Missing sandbox binary fails closed
- **WHEN** `[worker.sandbox] backend = "bwrap"` or `"auto"` is configured on a host lacking the required sandbox binary
- **THEN** the worker refuses to spawn with a configuration error rather than executing unsandboxed

#### Scenario: Linux `bwrap` isolates PID, IPC, UTS namespaces and detaches controlling session
- **WHEN** `bwrap` wraps a worker invocation on Linux
- **THEN** the generated command includes `--die-with-parent`, `--unshare-pid`, `--unshare-ipc`, `--unshare-uts`, and `--new-session`

## ADDED Requirements

### Requirement: Private home root and expanded credential confinement
`bwrap` and `sandbox-exec` SHALL deny `~/.shachar` and `~/.lotan` by default, re-exposing only this run's `StateRunDir`/`SchedulerRunDir` (RW), stealth `user-assets/`/`rendered/` (RO), stealth `tracker/`/`openspec/` (RW), and `usage.json` (RO), with `0700` ancestors on `bwrap`. Both SHALL mask expanded `$HOME`/`$XDG_CONFIG_HOME` creds, histories, and non-active harness auth with symlink resolution; `allow_credential_paths` applies RO after masks and NEVER unmasks `server.token`.

#### Scenario: Private `~/.shachar` secrets are isolated while run journals and stealth roots remain usable
- **WHEN** a worker runs under `bwrap` or `sandbox-exec` with `~/.shachar/server.token`, `~/.shachar/config.toml`, and sibling runs present
- **THEN** the sandbox denies reading `~/.shachar/server.token`, `~/.shachar/config.toml`, and sibling run directories, while allowing RW access to `StateRunDir` and `<StateDir>/runs/_scheduler` (with `0700` intermediate dirs on `bwrap`) and RO access to `usage.json` and stealth `user-assets/`/`rendered/`

#### Scenario: `allow_credential_paths` grants read-only opt-in without unmasking `server.token`
- **WHEN** local config sets `allow_credential_paths = ["~/.aws", "~/.config/shachar/otlp.env"]`
- **THEN** `~/.aws` and `~/.config/shachar/otlp.env` are readable and NOT writable inside the sandbox even if `extra_rw_paths` names `~`, while any entry naming or enclosing `~/.shachar/server.token`, `~/.lotan/server.token`, or `[server] token_file` (directly or via symlink) is refused before spawn

#### Scenario: Seatbelt resolves symlinks and denies writes on `sensitiveHome`
- **WHEN** `sandbox-exec` generates a profile on a host where `$HOME` or `~/.aws` passes through a symlink and `extra_rw_paths` includes `~`
- **THEN** the generated SBPL profile denies both `file-read*` and `file-write*` on both the lexical and symlink-resolved paths of every `sensitiveHome` entry

### Requirement: In-sandbox Git escape hardening
`bwrap` and `sandbox-exec` SHALL deny writes inside the sandbox to `<GitCommonDir>/hooks`, `<GitCommonDir>/config`, `<GitCommonDir>/info`, `<GitCommonDir>/modules`, `<GitCommonDir>/worktrees/<name>/config.worktree`, and linked-worktree `<WorktreeDir>/.git` without mutating host `<GitCommonDir>`. When `<WorktreeDir>/.git` is a main-checkout directory it SHALL remain writable while its protected subpaths stay read-only; a symlinked `<WorktreeDir>/.git` SHALL fail closed.

#### Scenario: In-sandbox `.git` escape paths are read-only while commits keep working
- **WHEN** a sandboxed worker runs in a linked worktree
- **THEN** `<GitCommonDir>/{hooks,config,info,modules}`, `<GitCommonDir>/worktrees/<name>/config.worktree`, and `<WorktreeDir>/.git` reject writes inside the sandbox while `<GitCommonDir>` objects/refs and `<WorktreeDir>` remain writable; in a main checkout where `<WorktreeDir>/.git` is a directory, `.git` itself stays writable while `hooks`, `config`, `info`, and `modules` are protected

### Requirement: Cross-platform proxy-only sandbox network relay
Under `network = "proxy-only"`, `shachar worker` SHALL run an in-process Go proxy relay to a required upstream proxy (`[worker.sandbox] proxy` or `HTTPS_PROXY`/`HTTP_PROXY`), failing closed if absent or targeting `shachar-server`. Linux (`bwrap --unshare-net`) SHALL bridge `127.0.0.1:<port>` via a `0700` UDS and `_sandbox-proxy-bridge`; macOS (`sandbox-exec`) SHALL allow only `localhost:<port>`, rewriting proxy env vars and clearing `NO_PROXY`.

#### Scenario: Cross-platform `network = "proxy-only"` relays to upstream proxy and blocks local `shachar-server`
- **WHEN** `[worker.sandbox] network = "proxy-only"` runs on Linux (`bwrap`) or macOS (`sandbox-exec`) with `HTTPS_PROXY=http://proxy.corp:8080`
- **THEN** Linux launches `bwrap --unshare-net` with a `0700` UDS bind and `shachar _sandbox-proxy-bridge` relaying `127.0.0.1:<ephemeral>` to `proxy.corp:8080`, macOS restricts Seatbelt outbound network strictly to `localhost:<ephemeral>` (not `localhost:*`), both clear `NO_PROXY`/`no_proxy`, and configuring an upstream targeting local `shachar-server` (`127.0.0.1:7420`) or omitting all upstream proxy settings fails closed
