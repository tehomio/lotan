# lotan/configuration Specification Delta

## ADDED Requirements

### Requirement: Usage agy_fallback key
The `[usage]` configuration table SHALL support an `agy_fallback` string key controlling automatic `agy` delegation fallback for `google-ai-ultra`, accepting `"auto"` (built-in default), `"off"`, or `"force"`. It MAY be set in any configuration layer (committed or local, with local overriding committed by ordinary layer order). Any other value SHALL be refused with a configuration error naming `usage.agy_fallback` and the layer that set it. `lotan config` SHALL surface `agy_fallback` in text and JSON output.

#### Scenario: Default agy_fallback when unset
- **WHEN** configuration is loaded without setting `[usage] agy_fallback`
- **THEN** `Usage.AgyFallback` defaults to `"auto"`

#### Scenario: Local layer overrides committed agy_fallback
- **WHEN** the committed layer sets `[usage] agy_fallback = "auto"` and the local layer sets `[usage] agy_fallback = "off"`
- **THEN** `Usage.AgyFallback` resolves to `"off"`

#### Scenario: Invalid agy_fallback value is refused
- **WHEN** a configuration layer sets `[usage] agy_fallback = "always"`
- **THEN** configuration loading fails with a configuration error naming `usage.agy_fallback` and that layer
