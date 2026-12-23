## ADDED Requirements

### Requirement: Local-only supervisor token file

`[server] supervisor_token_file` SHALL name the file with the supervisor's hub token, overridden by `$LOTAN_HUB_SUPERVISOR_TOKEN_FILE`. It SHALL be local-only, SHALL follow the file rules of `admin_token_file`, and SHALL be unreadable inside a worker sandbox.

#### Scenario: A committed supervisor token path is refused

- **WHEN** a repository commits `[server] supervisor_token_file` in `.agents/lotan.toml`
- **THEN** configuration loading refuses it with exit code `2`
