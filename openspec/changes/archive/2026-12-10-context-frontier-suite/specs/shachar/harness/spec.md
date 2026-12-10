# shachar/harness Specification Delta

## ADDED Requirements

### Requirement: Lotan offers user-scope `context-*` and `frontier-research-update` wrappers outside repository installs

Outside a repository install, Lotan SHALL offer every valid user-scope wrapper installed under `.shachar/pi-resources/skills/` for `shachar-context-{author,create,audit,test,eval}` and `shachar-frontier-research-update`, preserving each wrapper's `disable-model-invocation` frontmatter so only `shachar-context-author` is passively advertised alongside `shachar-skill-author` and `shachar-persona-author`.

#### Scenario: Non-repository session advertises only the three lifecycle routers

- **WHEN** a Pi session starts outside a Shachar repository install with a valid user-scope install
- **THEN** Lotan exposes `shachar-skill-author`, `shachar-persona-author`, and `shachar-context-author` passively, while keeping `shachar-context-{create,audit,test,eval}` and `shachar-frontier-research-update` available only on explicit invocation
