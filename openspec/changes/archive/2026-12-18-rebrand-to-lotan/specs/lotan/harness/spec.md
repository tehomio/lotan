## ADDED Requirements

### Requirement: Lotan harness extension private paths and CLI lookups
From Phase 1B onward, the Lotan Pi and Antigravity extension (source under `.lotan/harness/lotan/`) SHALL read `~/.lotan/usage.json` under `O_NOFOLLOW`, resolve `lotan` on `PATH`, use external agent prefix `lotan-agy-`, and read `LOTAN_*` harness env vars. Legacy `~/.shachar/usage.json`, `shachar`, `shachar-agy-`, and `TEVEL_*`/`SHACHAR_*` fallbacks SHALL work during Expand only and be removed in Contract.

#### Scenario: Lotan extension falls back to `~/.shachar/usage.json` during Expand
- **WHEN** `~/.lotan/usage.json` is absent and `~/.shachar/usage.json` exists during Expand
- **THEN** the extension falls back cleanly to `~/.shachar/usage.json` under `O_NOFOLLOW` and renders the usage footer without error

### Requirement: Lotan harness extension namespace selection and subagent bindings
The Lotan harness extension SHALL honor `LOTAN_TELEMETRY_NAMESPACE` (`"tevel"` default in Expand, `"lotan"` opt-in and sole Contract mode), emitting `lotan.*`, `lotan.version`, `service.name="lotan"`, `service.namespace="lotan"`, `<tmp>/lotan-telemetry-<uid>`, and `PI_SUBAGENT_EXTENSION_BINDINGS` key `"lotan-telemetry/1"` (`lotan_version`) when `"lotan"`. During Expand, subagents SHALL read both `"lotan-telemetry/1"` and `"tevel-telemetry/1"`.

#### Scenario: Background subagent child accepts `"lotan-telemetry/1"` binding
- **WHEN** a parent session launches a background subagent under `namespace = "lotan"` (or Contract)
- **THEN** `PI_SUBAGENT_EXTENSION_BINDINGS` carries `"lotan-telemetry/1"` with `lotan_version` and the child attaches to the parent trace and usage sink
