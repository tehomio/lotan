# lotan/configuration Specification Delta

## ADDED Requirements

### Requirement: Sandbox isolated network posture and host-port allowlist
`[worker.sandbox] network` SHALL accept `"isolated"` alongside `"full"` (default), `"none"`, and `"proxy-only"`, and `[worker.sandbox]` SHALL accept local-only `allow_host_ports` (default `[]`; TCP ports in `1..65535`, rendered as `[]` when empty in `lotan config` JSON). Both keys SHALL be refused in committed `.agents/lotan.toml` before decode.

#### Scenario: Out-of-range or committed `allow_host_ports` is refused
- **WHEN** a local config layer sets `allow_host_ports = [0]` (or `65536`), or `.agents/lotan.toml` sets `worker.sandbox.allow_host_ports` or `worker.sandbox.network`
- **THEN** `config.Load` fails naming the offending key

#### Scenario: Valid `network = "isolated"` and `allow_host_ports` render in `lotan config`
- **WHEN** a local config layer sets `[worker.sandbox] network = "isolated"` and `allow_host_ports = [4318, 5432]`
- **THEN** `config.Load` succeeds and `lotan config` JSON emits `"network": "isolated"` and `"allow_host_ports": [4318, 5432]` (and `[]` when unset)
