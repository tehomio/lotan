# lotan/observability/telemetry-config Specification

## Purpose
User telemetry configuration files, export protocols, per-signal routing, cleartext loopback guardrails, configured resource attributes, local disabled-mode logging, HTTP proxy/CA adherence, and XDG telemetry paths.

## Requirements
### Requirement: User telemetry configuration file location (R13)
When effective repo `[telemetry] enabled` is `false`, `lotan` SHALL skip all OTLP files and network export, and `lotan worker` SHALL export `OTEL_SDK_DISABLED=true` while stripping `TRACEPARENT` and `OTEL_EXPORTER_OTLP_*`. Otherwise, a valid `0600` `~/.lotan/repos/<key>/otlp.env` (`LOTAN_OTLP_CONFIG_FILE` in Lotan) SHALL override `$XDG_CONFIG_HOME/lotan/otlp.env` / `~/.config/lotan/otlp.env`.

#### Scenario: A pane process with an empty environment exports through the file
- **WHEN** `lotan report --phase` runs in a pane whose environment holds no `OTEL_*` variable and the user telemetry configuration file holds an endpoint and an `Authorization` header
- **THEN** its telemetry is exported to that endpoint carrying that header

#### Scenario: No file and no environment is silent
- **WHEN** neither the file nor any `OTEL_*` variable exists
- **THEN** the process writes nothing about telemetry configuration to stderr

#### Scenario: Disabled repository never leaks telemetry to personal global collector
- **WHEN** `~/.config/lotan/otlp.env` points to a reachable OTLP collector and a repository resolves `[telemetry] enabled = false`
- **THEN** `lotan` CLI/scheduler commands send zero HTTP/gRPC export requests to that collector and spawned worker environments contain `OTEL_SDK_DISABLED=true` and no `TRACEPARENT`

#### Scenario: Per-repo `otlp.env` overrides global collector
- **WHEN** `~/.lotan/repos/<key>/otlp.env` is a valid owner-owned `0600` file pointing to a corporate collector while `~/.config/lotan/otlp.env` points elsewhere
- **THEN** `lotan` and its Lotan worker sessions export to the per-repo collector only

### Requirement: User telemetry configuration file format (R13)

The file SHALL be UTF-8 lines. A blank line, or one whose first non-blank character is `#`, SHALL be ignored. Every other line SHALL be `KEY=VALUE` with KEY exactly one of `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_PROTOCOL`, `OTEL_EXPORTER_OTLP_HEADERS`, `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`, `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT`, `LOTAN_TELEMETRY_DISABLED`, `LOTAN_TELEMETRY_SIGNALS_OFF`, `LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES`, `LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES_ADD` or `LOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES` and VALUE the raw remainder of the line, with no quoting, `export` prefix or escapes. Headers and both resource-attribute keys SHALL use the OpenTelemetry environment grammar `key=value(,key=value)*` with percent-encoded values. `LOTAN_TELEMETRY_DISABLED` SHALL accept only `true`; `LOTAN_TELEMETRY_SIGNALS_OFF` SHALL be a non-empty, duplicate-free, comma-separated subset of `traces,metrics,logs`; `LOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES` SHALL be a decimal integer >= 0. The `LOTAN_TELEMETRY_*` keys SHALL be honoured from the file only, never from the environment. A file holding only `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_PROTOCOL` and `OTEL_EXPORTER_OTLP_HEADERS` SHALL be read exactly as before this change, and the Go processes and the harness adapter SHALL pass every case of `internal/telemetry/testdata/user-config-vectors.json`.

The shared legacy `unknown-otel-key` case SHALL remain a grammar-refusal case. In `internal/telemetry/testdata/otlp-config-vectors.json`, only its `file.content` key token SHALL change from `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` to `OTEL_EXPORTER_OTLP_UNSUPPORTED_TEST_KEY`, which SHALL remain unsupported. Its name, order, count, environment, mode, value, newline, expected grammar refusal, empty effective settings and null URL/headers SHALL remain unchanged. Every other byte of that legacy fixture and all of `contract-vectors.json` SHALL remain unchanged. This sole exception supersedes blanket legacy-fixture immutability wording; it SHALL NOT withdraw per-signal endpoint support or permit consumer-specific expectations.

Positive cases in the planned shared `user-config-vectors.json` SHALL independently exercise each supported per-signal file-endpoint key with absent, empty and non-empty same-key environment values. The Go reader/resolver and renderer SHALL exercise those inputs, checking accepted file values and resolved endpoint values/sources. The harness adapter SHALL consume the same shared expectations without skips, private fixture copies or runtime-specific overrides.

#### Scenario: A supported per-signal file endpoint is accepted

- **WHEN** a valid private file supplies a traces, metrics or logs endpoint in a shared positive case
- **THEN** the reader accepts the file, preserves its endpoint value, and resolves source=file for absent or empty same-key environment, or source=env for a different non-empty environment value; the Go renderer round-trips the same input

#### Scenario: The named unknown-key case still refuses

- **WHEN** the shared `unknown-otel-key` case supplies `OTEL_EXPORTER_OTLP_UNSUPPORTED_TEST_KEY=http://h:4318` followed by its existing newline
- **THEN** both readers refuse with grammar, empty effective settings and null URL/headers, retaining the case's other fields unchanged

#### Scenario: A percent-encoded header is decoded

- **WHEN** the file's headers line is `OTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20abc`
- **THEN** the exporter sends the header `Authorization` with value `Bearer abc`

#### Scenario: A LOTAN_TELEMETRY_* variable in the environment is ignored

- **WHEN** the environment holds `LOTAN_TELEMETRY_DISABLED=true` and the file holds an endpoint and no marker
- **THEN** telemetry is exported to the file's endpoint

### Requirement: User telemetry configuration file refusal (R13)

A reader SHALL refuse the whole file when it is not a regular file, is a symbolic link, is owned by another user, grants any permission to group or other, exceeds 16 KiB, repeats a key, or holds a line that is not blank, a comment or an accepted `KEY=VALUE`. A reader SHALL also refuse the whole file when it carries `LOTAN_TELEMETRY_DISABLED` together with any `OTEL_EXPORTER_OTLP_*` key or `LOTAN_TELEMETRY_SIGNALS_OFF`, when a `LOTAN_TELEMETRY_*` value breaks its grammar, or when its resource attributes break the bounds (at most 16 keys across both attribute keys; key matching `^[A-Za-z][A-Za-z0-9._-]{0,127}$`; value of 1 to 128 bytes on one line with no control, format, line-separator or paragraph-separator code point). A refused file SHALL contribute no value and SHALL never enable the local log, and the process SHALL write one stderr line naming the file's path and the broken rule; every refusal names the key and never the value.

#### Scenario: A readable-by-others file is refused and named

- **WHEN** the file is mode 0640 and no `OTEL_*` variable is set
- **THEN** the process exports nothing and writes one stderr line naming the file's path and the permission rule, and no value from the file appears in any output

#### Scenario: A symbolic link is refused

- **WHEN** the file path is a symbolic link to a mode-0600 file
- **THEN** the file is refused naming the symbolic-link rule

#### Scenario: The marker with an endpoint is refused

- **WHEN** the file holds `LOTAN_TELEMETRY_DISABLED=true` and `OTEL_EXPORTER_OTLP_ENDPOINT`
- **THEN** the file is refused, nothing is written to the local log, and no value from the file appears in any output

### Requirement: User telemetry configuration file cleartext endpoint refusal (R13)

A reader SHALL also refuse the whole file when its own values hold a non-empty `OTEL_EXPORTER_OTLP_HEADERS` and a non-empty `OTEL_EXPORTER_OTLP_ENDPOINT` that is neither `https://` nor `http://` to exactly `localhost`, a canonical `127.x.x.x` address or `[::1]` with no userinfo, the scheme and host compared ASCII case-insensitively; this is judged on the file's own values, so an environment endpoint does not rescue the file.

#### Scenario: Headers with a cleartext endpoint are refused

- **WHEN** the file holds `OTEL_EXPORTER_OTLP_ENDPOINT=http://gw.example:4318` and an `Authorization` header, and the environment holds `OTEL_EXPORTER_OTLP_ENDPOINT=https://gw.example:4318`
- **THEN** the file is refused naming the cleartext-endpoint rule, telemetry is exported to the environment's endpoint without the file's header, and no value from the file appears in any output

#### Scenario: Headers with a loopback http endpoint are accepted

- **WHEN** the file holds `OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318` and an `Authorization` header and no `OTEL_*` variable is set
- **THEN** telemetry is exported to that endpoint carrying that header

### Requirement: User telemetry configuration precedence (R13)

The effective value of each `OTEL_EXPORTER_OTLP_*` key the file may carry, per-signal endpoints included, SHALL be the process environment's value when that is non-empty, otherwise the file's value. `OTEL_SDK_DISABLED` and the per-signal `OTEL_EXPORTER_OTLP_<SIGNAL>_HEADERS` and TLS variables SHALL be read from the environment only, and `OTEL_SDK_DISABLED=true` SHALL disable telemetry, local log included, whatever the file holds. An accepted file carrying `LOTAN_TELEMETRY_DISABLED` SHALL disable export whatever `OTEL_*` variables the environment holds. A signal listed in `LOTAN_TELEMETRY_SIGNALS_OFF` SHALL be off even when the environment names an endpoint for it.

#### Scenario: The environment overrides the file key by key

- **WHEN** the environment holds `OTEL_EXPORTER_OTLP_ENDPOINT` and the file holds a different endpoint and headers
- **THEN** telemetry is exported to the environment's endpoint carrying the file's headers

#### Scenario: Disabled wins over the file

- **WHEN** `OTEL_SDK_DISABLED=true` is set and a valid file exists
- **THEN** nothing is exported and nothing is written to the local log

#### Scenario: The marker beats the environment

- **WHEN** the file holds `LOTAN_TELEMETRY_DISABLED=true` and the environment holds `OTEL_EXPORTER_OTLP_ENDPOINT=https://gw.example`
- **THEN** nothing is exported

### Requirement: User telemetry configuration is read once and never propagated (R13)

Every lotan process SHALL read the file once at process start, before its first export, and the harness adapter SHALL read it once when it loads. Neither SHALL write any file value into its own environment or into a child's environment; the worker environment of R10 is unchanged.

#### Scenario: A worker's environment carries no file value

- **WHEN** the scheduler spawns a worker on a machine with a valid file and no `OTEL_EXPORTER_OTLP_*` variable in its environment
- **THEN** the worker environment holds no `OTEL_EXPORTER_OTLP_ENDPOINT` or `OTEL_EXPORTER_OTLP_HEADERS` variable

### Requirement: Export protocol (R13)

The effective protocol SHALL be unset or `http/protobuf` (unchanged) or `grpc`; any other value SHALL be refused as before, and a file-sourced value SHALL never be echoed. Under `grpc` an endpoint SHALL be `scheme://host[:port]` with an empty or `/` path, `https` meaning TLS and `http` meaning plaintext, and headers SHALL travel as gRPC metadata. The same TLS variables SHALL apply to both protocols, and each process mode SHALL keep one timeout, retry and flush policy for both.

#### Scenario: gRPC export

- **WHEN** the effective protocol is `grpc` and the endpoint is `https://gw.example:4317`
- **THEN** every signal is exported over gRPC with TLS carrying the configured headers as gRPC metadata

### Requirement: Per-signal routing (R13)

A signal SHALL export when the general endpoint or its own endpoint resolves non-empty and it is not listed in `LOTAN_TELEMETRY_SIGNALS_OFF`. Under `http/protobuf` the general endpoint SHALL get `/v1/<signal>` appended and a per-signal endpoint SHALL be used verbatim. Headers SHALL go to every exporting signal.

#### Scenario: One signal is turned off

- **WHEN** the file holds an https endpoint and `LOTAN_TELEMETRY_SIGNALS_OFF=logs` and the environment holds `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT`
- **THEN** traces and metrics are exported and logs are not

### Requirement: Cleartext endpoints are loopback only (R13)

The cleartext rule SHALL apply to the general endpoint and to each per-signal endpoint under both protocols: `https`, or `http` only to localhost, a canonical 127.x.x.x literal or [::1].

#### Scenario: A remote http endpoint is refused

- **WHEN** the effective traces endpoint is `http://gw.example:4318` and the file holds headers
- **THEN** the file is refused naming the cleartext-endpoint rule and no header is sent in plain text

### Requirement: Configured resource attributes (R13)

Configured resource attributes SHALL be OpenTelemetry resource attributes on traces, metrics and logs from every lotan process, whether exported or written to the local log. With neither `LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES` nor `LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES_ADD` present the resource SHALL be unchanged.

#### Scenario: No configured attributes

- **WHEN** the file carries neither attribute key
- **THEN** every signal's resource is exactly today's

### Requirement: Configured resource attribute precedence (R13)

Attributes in `LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES_ADD` SHALL be added only where the process's own resource (its own attributes and its `OTEL_RESOURCE_ATTRIBUTES` handling) has no such key; attributes in `LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES` SHALL then be set, replacing any earlier value. The merge SHALL run after every existing resource transformation, so all three signals carry the same configured set.

#### Scenario: A local attribute overrides, a committed one only adds

- **WHEN** the file holds `LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES=service.namespace=lab` and `LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES_ADD=service.name=x,team=core`
- **THEN** every signal carries `service.namespace=lab`, `team=core` and the process's own `service.name`

### Requirement: Local telemetry log while disabled (R13)

While the accepted file carries `LOTAN_TELEMETRY_DISABLED` and the cap is not 0, a process SHALL build the providers of an exporting process with all three signals on, replace only the network exporters with local-log writers, open no socket and hold no header or credential; redaction, scrubbing and attribute bounds SHALL apply unchanged. Otherwise the local log SHALL be written by no process.

#### Scenario: Disabled telemetry is logged locally

- **WHEN** the file holds only `LOTAN_TELEMETRY_DISABLED=true` and a tick spawns a run
- **THEN** the tick span is appended to `traces.jsonl` and nothing is sent over the network

#### Scenario: No local log while enabled

- **WHEN** telemetry is enabled, unconfigured, refused, the cap is 0, or `OTEL_SDK_DISABLED=true`
- **THEN** no process writes the local log

### Requirement: Local telemetry log location (R13)

The cap SHALL be `LOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES`, 104857600 when absent, set from `[telemetry] local_log_max_bytes`. The directory SHALL be `$XDG_STATE_HOME/lotan/telemetry` when `XDG_STATE_HOME` is absolute, else `~/.local/state/lotan/telemetry`, created mode 0700 with files mode 0600; a directory or file that is a symlink, not owned by the user or more permissive SHALL never be written to.

#### Scenario: Files are private

- **WHEN** a disabled process writes the local log in a fresh state directory
- **THEN** the directory has mode 0700 and each file mode 0600

### Requirement: Local telemetry log format (R13)

The active files SHALL be `traces.jsonl`, `metrics.jsonl` and `logs.jsonl`; each line SHALL be one OTLP export request in the OTLP JSON encoding, appended by a single O_APPEND write.

#### Scenario: One request per line

- **WHEN** a disabled process flushes a batch of spans
- **THEN** `traces.jsonl` gains one line that parses as an OTLP JSON trace export request

### Requirement: Local telemetry log rotation and cap (R13)

The segment limit SHALL be S = min(4194304, cap/8), at least 1. Before an append that would take an active file past S the writer SHALL rename it to `<signal>-<UTC yyyymmddThhmmssZ>-<8 lowercase hex>.jsonl` (a rename lost to another process is ignored), then delete rotated files oldest first until every `*.jsonl` in the directory plus the pending line is at most the cap. A line longer than S SHALL be dropped.

#### Scenario: The directory stays within the cap

- **WHEN** `LOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES=1048576` and a process writes several MiB of telemetry
- **THEN** the oldest rotated files are deleted and the directory's `*.jsonl` files never total more than 1048576 bytes

### Requirement: Local telemetry log failures are contained (R13)

A writer SHALL never delete an active file and SHALL tolerate files that vanish. A local-log failure SHALL never fail, block or delay the process beyond its flush budget and SHALL be reported at most once per process on stderr, without content.

#### Scenario: An unwritable directory

- **WHEN** the state directory is owned by another user
- **THEN** nothing is written, the command's exit status is unchanged, and one stderr line without content is printed

### Requirement: Universal HTTP proxy and custom CA adherence
Every outbound HTTP client in `lotan` (including subscription usage polling, OTLP HTTP/gRPC export, supervisor hub heartbeats, and notification webhooks) SHALL honor standard `HTTP_PROXY`, `HTTPS_PROXY`, and `NO_PROXY` environment variables and merge PEM certificates from `LOTAN_CA_BUNDLE`, `SSL_CERT_FILE`, and `REQUESTS_CA_BUNDLE` with the system trust store without ever enabling `InsecureSkipVerify`. Loopback hub gRPC connections SHALL bypass `HTTP_PROXY`.

#### Scenario: Usage poller and webhooks traverse corporate HTTPS proxy with custom CA
- **WHEN** `HTTPS_PROXY` and `LOTAN_CA_BUNDLE` point to an intercepting test proxy signed by a custom test CA
- **THEN** outbound HTTP requests connect through the proxy, verify TLS against the custom CA, and still refuse HTTP redirects that could leak credentials

### Requirement: XDG telemetry paths and `otlp.env` keys
User OTLP config SHALL resolve `$XDG_CONFIG_HOME/lotan/otlp.env` and local logs SHALL resolve `$XDG_STATE_HOME/lotan/telemetry`. File-only `otlp.env` keys SHALL use `LOTAN_TELEMETRY_*`, and the per-repo worker override SHALL use `LOTAN_OTLP_CONFIG_FILE`; `SHACHAR_TELEMETRY_*` keys SHALL NOT be read.

#### Scenario: `SHACHAR_TELEMETRY_*` keys in `otlp.env` are not honored
- **WHEN** `otlp.env` sets `SHACHAR_TELEMETRY_DISABLED=true` and no `LOTAN_TELEMETRY_DISABLED`
- **THEN** telemetry is not disabled by that key
