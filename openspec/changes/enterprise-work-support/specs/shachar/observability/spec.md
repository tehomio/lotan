# shachar/observability Specification Delta

## ADDED Requirements

### Requirement: Per-repo runtime `[telemetry]` enforcement and per-repo OTLP override
`shachar` SHALL resolve the repository's `[telemetry]` policy before installing OpenTelemetry providers. When effective `telemetry.enabled` is `false`, `shachar` SHALL export nothing over the network regardless of `~/.config/shachar/otlp.env`, and `shachar worker` SHALL export `OTEL_SDK_DISABLED=true` while stripping `TRACEPARENT` and `OTEL_EXPORTER_OTLP_*`. A valid `0600` `~/.shachar/repos/<key>/otlp.env` SHALL override the global file in Go and Lotan (`SHACHAR_OTLP_CONFIG_FILE`).

#### Scenario: Disabled repository never leaks telemetry to personal global collector
- **WHEN** `~/.config/shachar/otlp.env` points to a reachable OTLP collector and a repository resolves `[telemetry] enabled = false`
- **THEN** `shachar` CLI/scheduler commands send zero HTTP/gRPC export requests to that collector and spawned worker environments contain `OTEL_SDK_DISABLED=true` and no `TRACEPARENT`

#### Scenario: Per-repo `otlp.env` overrides global collector
- **WHEN** `~/.shachar/repos/<key>/otlp.env` is a valid owner-owned `0600` file pointing to a corporate collector while `~/.config/shachar/otlp.env` points elsewhere
- **THEN** `shachar` and its Lotan worker sessions export to the per-repo collector only

### Requirement: Universal HTTP proxy and custom CA adherence
Every outbound HTTP client in `shachar` (including subscription usage polling, OTLP HTTP/gRPC export, supervisor hub heartbeats, and notification webhooks) SHALL honor standard `HTTP_PROXY`, `HTTPS_PROXY`, and `NO_PROXY` environment variables and merge PEM certificates from `SHACHAR_CA_BUNDLE`, `SSL_CERT_FILE`, and `REQUESTS_CA_BUNDLE` with the system trust store without ever enabling `InsecureSkipVerify`. Loopback hub gRPC connections SHALL bypass `HTTP_PROXY`.

#### Scenario: Usage poller and webhooks traverse corporate HTTPS proxy with custom CA
- **WHEN** `HTTPS_PROXY` and `SHACHAR_CA_BUNDLE` point to an intercepting test proxy signed by a custom test CA
- **THEN** outbound HTTP requests connect through the proxy, verify TLS against the custom CA, and still refuse HTTP redirects that could leak credentials
