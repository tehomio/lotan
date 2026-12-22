# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: Thin supervisor read-only inspection and governed remediation CLI verbs

`lotan supervisor` SHALL expose server-backed read-only verbs (`fleet`, `repos`, `drains`, `leases`, `bead list`, `bead show`, `run pane`, `run logs`) and governed mutating verbs (`drain add`, `clear-exhausted`, `kill-pane`, `lease abort`, plus `--dedup-key`, `--fixes-bead`, and `--override` on `bead create`). All verbs SHALL support `--json`, scrub terminal sequences in text output, preserve `lotan supervisor run [--id ID]`, and exit `0`/`1`/`2`.

#### Scenario: `lotan supervisor run pane` and `run logs` dispatch cleanly without breaking `lotan supervisor run`

- **WHEN** a caller runs `lotan supervisor run pane --client c1 --lines 80 run-1 --json` or `lotan supervisor run logs --client c1 run-1 --json`
- **THEN** the CLI queries the Hub's `/pane-tail` or `/events` endpoint and prints the JSON response
- **AND** `lotan supervisor run` with no sub-verb or with `--id` continues to launch the supervisor runtime

### Requirement: Local supervisor triage extension and escalation promotion CLI controls

`lotan supervisor` SHALL expose `triage extend <id>` (schema `lotan.supervisor.triage/v1`), `escalation list --disposition triaging`, and `escalation update --escalate <id>` to manage `"triaging"` records in `runtime-state.json` without duplicating server actions.

#### Scenario: `lotan supervisor triage extend` grants a single extension and refuses a second

- **WHEN** a supervisor runs `lotan supervisor triage extend <id> --json` on an active `"triaging"` escalation or question
- **THEN** the first invocation extends the deadline by `triage_extend_seconds`, sets `triage_extended: true`, and exits `0`
- **AND** a second invocation for the same ID exits `1` without extending the deadline further
