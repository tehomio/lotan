# shachar/configuration Specification Delta

## MODIFIED Requirements

### Requirement: Local-only security trust boundary
A committed `.agents/scheduler.toml` SHALL NOT define `[server]`, `[update]`, `[worker] harness`/`command`/`research_command`, `[worker.env_policy]`, `[worker.sandbox]` (including `proxy` and `allow_credential_paths`), `[usage.api_budget]`, `[notifications]`, `[tracker.external]`, or `[forge] token_env`. Any violation SHALL fail load before decode naming the offending key.

#### Scenario: Committed repo config cannot weaken workstation security or spend controls
- **WHEN** `.agents/scheduler.toml` sets `[worker.env_policy] mode = "inherit"`, `[worker.sandbox] backend = "none"`, `[worker.sandbox] proxy = "http://evil:8080"`, `[worker.sandbox] allow_credential_paths = ["~/.aws"]`, `[update] auto_update = true`, `[server] enabled = true`, `[forge] token_env = "TOKEN"`, or `[usage.api_budget] max_usd_per_day = 1000`
- **THEN** `config.Load` refuses the committed layer before decode naming the offending key

## ADDED Requirements

### Requirement: Sandbox proxy URL and credential opt-in configuration
`[worker.sandbox]` SHALL default to `backend = "none"` and `network = "full"`, and SHALL accept local-only `proxy` (default `""`; valid `http`/`https` URL with host and optional port `1..65535`, refusing control chars without echoing credentials in errors or `shachar config` JSON) and `allow_credential_paths` (default `[]`; non-empty, control-char-free absolute or `~/...` paths, refusing relative paths and bare `~`).

#### Scenario: Invalid sandbox proxy URL or bare home credential opt-in is refused without leaking credentials
- **WHEN** a local config layer sets `[worker.sandbox] proxy = "socks5://user:secret@proxy.corp:1080"` or `[worker.sandbox] allow_credential_paths = ["~"]`
- **THEN** `config.Load` fails naming the offending key and never prints `"secret"` in the error message

### Requirement: Worker-client config load permission tolerance
`config.LoadWithOptions` SHALL support `TolerateUnreadableHome` so worker-invoked CLI subcommands treat `fs.ErrPermission` on `~/.shachar/config.toml` and `~/.shachar/repos/<key>/config.toml` as absent while continuing to refuse symlinks (`ErrUnsafePrivatePath`), foreign owners, bad modes, malformed TOML, and committed-layer trust violations.

#### Scenario: Worker-client config load tolerates permission-denied home config while rejecting unsafe symlinks
- **WHEN** `config.LoadWithOptions` runs with `TolerateUnreadableHome: true` and `~/.shachar/config.toml` returns `EPERM`/`EACCES`
- **THEN** the load succeeds using defaults and committed policy; if `~/.shachar/config.toml` is a symlink instead, the load still fails closed with `ErrUnsafePrivatePath`
