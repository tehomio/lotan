# lotan/configuration Specification Delta

## ADDED Requirements

### Requirement: Local-only `[server]` worker-mode configuration
The local-only `[server]` table SHALL accept `mode` (`"standalone"` default, or `"worker"`), `worker_tags` (optional list of lowercase tag strings matching `[a-z0-9._-]+`), and `lease_renew_interval` (optional Go duration string). Every `[server]` key SHALL continue to be refused in the committed `.agents/lotan.toml` layer.

#### Scenario: Invalid `[server] mode` or committed-layer placement is refused
- **WHEN** a user sets `[server] mode = "invalid"` in `~/.lotan/config.toml` or places `[server] mode = "worker"` in committed `.agents/lotan.toml`
- **THEN** configuration loading fails with an error naming the offending key
