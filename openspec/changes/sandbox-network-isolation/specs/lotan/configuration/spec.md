# lotan/configuration Specification Delta

## MODIFIED Requirements

### Requirement: Sandbox proxy URL and credential opt-in configuration
`[worker.sandbox]` SHALL default to `backend = "none"`, `network = "full"`, and `allow_host_ports = []`, accepting `network` values `"full"`, `"isolated"`, `"none"`, and `"proxy-only"`. It SHALL accept local-only `proxy` (valid `http`/`https` URL, never echoing credentials), `allow_credential_paths` (absolute or `~/...` paths, refusing bare `~`), and `allow_host_ports` (TCP ports `1..65535`, rendered as `[]` when empty in `lotan config` JSON).

#### Scenario: Invalid sandbox proxy URL or bare home credential opt-in is refused without leaking credentials
- **WHEN** a local config layer sets `[worker.sandbox] proxy = "socks5://user:secret@proxy.corp:1080"` or `[worker.sandbox] allow_credential_paths = ["~"]`
- **THEN** `config.Load` fails naming the offending key and never prints `"secret"` in the error message

#### Scenario: Out-of-range or committed `allow_host_ports` is refused
- **WHEN** a local config layer sets `allow_host_ports = [0]` (or `65536`), or `.agents/lotan.toml` sets `worker.sandbox.allow_host_ports` or `worker.sandbox.network`
- **THEN** `config.Load` fails naming the offending key

#### Scenario: Valid `network = "isolated"` and `allow_host_ports` render in `lotan config`
- **WHEN** a local config layer sets `[worker.sandbox] network = "isolated"` and `allow_host_ports = [4318, 5432]`
- **THEN** `config.Load` succeeds and `lotan config` JSON emits `"network": "isolated"` and `"allow_host_ports": [4318, 5432]` (and `[]` when unset)
