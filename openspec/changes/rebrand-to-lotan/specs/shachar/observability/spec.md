## ADDED Requirements

### Requirement: Namespace-controlled metrics, attributes, and service identity
During Expand, telemetry SHALL obey `[telemetry] namespace`: `"tevel"` (default) emits `service.name="shachar"`, `service.namespace="tevel"`, `tevel.shachar.version`, and `tevel.*` custom metrics/attributes; `"lotan"` emits `service.name="lotan"`, `service.namespace="lotan"`, `lotan.version`, and `lotan.*`. Standard OTel conventions (`gen_ai.*`, `service.*`, `outcome`) SHALL remain unchanged. In Contract, `tevel` SHALL be removed.

#### Scenario: `namespace = "lotan"` renames custom metrics and version attribute without altering `gen_ai.*`
- **WHEN** effective `[telemetry] namespace` is `"lotan"` and a process records metrics and spans
- **THEN** resource attributes carry `service.name = "lotan"`, `service.namespace = "lotan"`, and `lotan.version`, custom metrics emit under `lotan.*`, and `gen_ai.client.token.usage` keeps its OTel semantic name with `lotan.*` custom labels

### Requirement: XDG telemetry paths and `otlp.env` key migration
User OTLP config SHALL resolve `$XDG_CONFIG_HOME/lotan/otlp.env` and local logs SHALL resolve `$XDG_STATE_HOME/lotan/telemetry`, with fallback to `shachar/` during Expand only. File-only `otlp.env` keys SHALL use `LOTAN_TELEMETRY_*`, accepting `SHACHAR_TELEMETRY_*` during Expand (refusing mixed duplicates with `duplicate-key`), and per-repo worker override SHALL use `LOTAN_OTLP_CONFIG_FILE` (dual-exported in Expand).

#### Scenario: Mixed `LOTAN_TELEMETRY_DISABLED` and `SHACHAR_TELEMETRY_DISABLED` in one `otlp.env` is refused
- **WHEN** `otlp.env` contains both `LOTAN_TELEMETRY_DISABLED=true` and `SHACHAR_TELEMETRY_DISABLED=false` during Expand
- **THEN** the OTLP config reader ignores the file with rule `duplicate-key`
