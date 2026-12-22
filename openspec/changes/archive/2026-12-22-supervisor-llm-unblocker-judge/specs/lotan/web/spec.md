# lotan/web Specification Delta

## ADDED Requirements

### Requirement: Hub UI excludes `triaging` escalations from operator attention badges

`SupervisorInfo` SHALL expose `triaging_escalations` separately from `open_escalations`, and `SupervisorEscalation` SHALL expose `triage_delivered_at`, `triage_deadline_at`, and `triage_extended`. The Hub Web UI SHALL exclude `"triaging"` escalations from operator attention badges and Needs Decision panels, and SHALL display them in a quiet, collapsible secondary section meeting WCAG 2.2 AA.

#### Scenario: Active triaging escalation does not trigger operator attention badges

- **WHEN** a supervisor reports 0 `"needs_decision"`, 1 `"parked"`, and 2 `"triaging"` escalations
- **THEN** the Hub UI shows 0 operator attention items in `Overview` and `Supervisors` badges and renders the 2 items inside the collapsed secondary Triaging section with their deadlines and extended indicator
