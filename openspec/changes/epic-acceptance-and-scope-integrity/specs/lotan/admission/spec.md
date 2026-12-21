## ADDED Requirements

### Requirement: Epic acceptance gate holds `openspec_change` epic merge until `head_sha` pass or waiver

For any finished epic whose metadata (or notes fallback) names an `openspec_change` and whose effective lifecycle `[acceptance] mode` resolves to `"required"` (the default), the scheduler and `lotan-server` SHALL hold epic integration PR merge and epic closure until epic bead metadata `acceptance_json` records either `status == "passed"` for the exact current `head_sha` of `epic/<id>` or an audited `RoleAdmin` waiver pinned to that exact `head_sha`. Any new commit advancing `epic/<id>` SHALL invalidate a prior `head_sha` pass or waiver. Epics without `openspec_change`, or repositories with `[acceptance] mode = "off"`, SHALL bypass the acceptance gate.

#### Scenario: Finished `openspec_change` epic waits for `head_sha`-pinned acceptance pass

- **WHEN** all implementation children under an `openspec_change` epic close and `origin/epic/<id>` is ahead of `origin/main` at commit `SHA1` with no `acceptance_json` pass or waiver for `SHA1`
- **THEN** the closeout gate holds the epic open and refuses to merge its integration PR until acceptance passes or is waived for `SHA1`

#### Scenario: Advancing `epic/<id>` invalidates a previous acceptance pass

- **WHEN** `acceptance_json` records `status == "passed"` for `SHA1` and a subsequent commit pushes `SHA2` to `epic/<id>`
- **THEN** `SHA1`'s attestation no longer satisfies the gate for `SHA2`, and merge remains blocked until `SHA2` passes acceptance or receives a `RoleAdmin` waiver

#### Scenario: Non-OpenSpec epic or `mode = "off"` bypasses acceptance gate

- **WHEN** a finished epic carries no `openspec_change` (or `[acceptance] mode = "off"` is configured)
- **THEN** closeout proceeds without requiring an acceptance run or waiver

### Requirement: Dispatched isolated acceptance worker with bounded remediation and guardrail escalation

When an `openspec_change` epic needs acceptance for the current `head_sha` of `epic/<id>`, `hubdispatch` (via `DispatchLease` with `workflow = "acceptance"` and `target_branch = "epic/<id>"`) or the standalone scheduler SHALL dispatch an isolated read-only acceptance worker running `lotan-epic-acceptance` (`plan-architect` + `sdet` + hermetic checks) on that exact `head_sha`. The worker SHALL emit a structured JSON report (`lotan.epic.acceptance.report/v1`); the hub or scheduler SHALL validate its schema, `head_sha` pin, round cap (`max_remediation_rounds`, default `2`), and guardrails (`never_unattended`, `needs-human`, `spec-contradiction`). On a remediable failure within the round cap, the hub or scheduler SHALL atomically file deduplicated child remediation beads under the epic so the active drain builds them onto `epic/<id>`; on guardrail violation, round-cap exhaustion, or a malformed/mismatched-SHA report, it SHALL fail closed to `status = "escalated"`, file zero remediation beads, and escalate to a human.

#### Scenario: Remediable acceptance gaps file child remediation beads within round cap

- **WHEN** an acceptance worker reports `verdict = "fail"` at round `1` of `2` with a blocking `missing-requirement` gap carrying no guarded labels
- **THEN** the hub or scheduler persists `status = "remediating"` and `rounds_used = 1` in `metadata.acceptance_json`, atomically creates the deduplicated child remediation bead under the epic, and releases the epic bead back to `open` so the active drain builds the fix onto `epic/<id>`

#### Scenario: Guardrail violation, round-cap exhaustion, or malformed report escalates fail-closed

- **WHEN** an acceptance worker reports a `spec-contradiction` or `needs-human` gap, carries a `never_unattended` label, exceeds `max_remediation_rounds`, or emits a malformed or wrong-`head_sha` report
- **THEN** the hub or scheduler persists `status = "escalated"` in `metadata.acceptance_json`, creates zero remediation beads, holds the epic PR merge, and alerts the operator or connected supervisors
