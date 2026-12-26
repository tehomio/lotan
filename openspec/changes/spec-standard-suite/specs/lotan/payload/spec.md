# `lotan/payload` Delta Specification

## ADDED Requirements

### Requirement: The payload and renders carry the `lotan-spec-*` suite and standalone `spec_check.py`

The embedded payload SHALL bundle `.lotan/skills/lotan-spec-{author,create,audit,enforce}.md` (excluding their `evals/` and `tests/` directories) and `.lotan/scripts/spec_check.py`. User and repository renders SHALL include wrappers for all four skills in `adapters.UserScopeSkills`, with `lotan-spec-author` passively advertised and `lotan-spec-{create,audit,enforce}` carrying `disable-model-invocation: true`.

#### Scenario: User-scope install publishes all 20 lifecycle skills and `spec_check.py`

- **WHEN** `lotan init --yes` installs the user core and renders user-scope adapters
- **THEN** `~/.lotan/user-assets/.lotan/scripts/spec_check.py` exists and all four `lotan-spec-*` wrappers render under `~/.lotan/user-assets/rendered/.agents/skills/`
- **AND** only the four `*-author` routers omit `disable-model-invocation: true` while `lotan-spec-{create,audit,enforce}` carry it
