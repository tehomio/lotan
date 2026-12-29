## MODIFIED Requirements

### Requirement: Bundled qa-breaker review persona with audited shell-review isolation
Payload SHALL bundle `.lotan/personas/qa-breaker.md` (`role = "review"`) across Pi, Claude, Codex, and Agy. Pi/Claude SHALL mask edit/write/spawn while keeping shell; Agy SHALL grant `run_command` only via `review_shell` while masking canonical and legacy write/edit/spawn tools (`write_file`, `edit_file`, `write_to_file`, `replace_file_content`, `invoke_subagent`), verified by `personaaudit`. `qa-breaker` MUST receive only specs, public interfaces, and git diff, and leave a clean tree.

#### Scenario: qa-breaker renders safely across all harnesses while other reviewers stay shell-masked on Agy
- **WHEN** `mise run go:adapters:render` and `mise run go:personas:lint` run
- **THEN** `qa-breaker` masks `edit`/`write` on Pi/Claude and receives `run_command` without `write_file`/`edit_file`/`write_to_file`/`replace_file_content`/`invoke_subagent` on Agy
- **AND** granting `run_command` to any review persona not declared in `review_shell` fails `personaaudit`
