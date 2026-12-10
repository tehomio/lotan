# shachar/payload Specification Delta

## ADDED Requirements

### Requirement: The payload and user scope carry the `context-*` suite and `frontier-research-update`

The embedded payload SHALL carry `.shachar/skills/shachar-context-{author,create,audit,test,eval}.md` and `.shachar/skills/shachar-frontier-research-update.md`. The user scope SHALL publish one private Pi wrapper (`.shachar/pi-resources/skills/<name>/SKILL.md`) for each of the 16 `UserScopeSkills` (5 `shachar-skill-*`, 5 `shachar-persona-*`, 5 `shachar-context-*`, and `shachar-frontier-research-update`), with `shachar-context-author` passively advertised and the 4 `shachar-context-*` siblings plus `shachar-frontier-research-update` carrying `disable-model-invocation: true`.

#### Scenario: User-scope install writes all 16 lifecycle skill wrappers

- **WHEN** `shachar init --user --yes` runs
- **THEN** `.shachar/pi-resources/skills/<name>/SKILL.md` is written for each of the 16 `UserScopeSkills`, carrying `disable-model-invocation: true` on `shachar-context-{create,audit,test,eval}` and `shachar-frontier-research-update` and omitting it on `shachar-context-author`
