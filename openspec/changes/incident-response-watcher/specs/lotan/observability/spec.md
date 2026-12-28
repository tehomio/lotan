## ADDED Requirements

### Requirement: Bounded-cardinality lotan.incident.* OpenTelemetry metrics

`lotan-server` SHALL emit six bounded-cardinality OpenTelemetry metrics for the Incident Response Watcher: `lotan.incident.checks` (counter), `lotan.incident.check.duration` (histogram, seconds), `lotan.incident.open` (gauge), `lotan.incident.remediations` (counter), `lotan.incident.notifications` (counter), and `lotan.incident.runners.connected` (gauge). Dynamic check and playbook labels SHALL be capped per repository at 32 distinct values (notifier labels at 16) with overflow bucketed to `"other"`, and high-cardinality identifiers (`incident_id`, `job_id`, `fingerprint`, `pod`, `bead_id`, commit SHAs) SHALL never appear as metric attributes.

#### Scenario: Check, open incident, remediation, notification, and runner metrics enforce per-repo cardinality caps and omit high-cardinality identifiers

- **WHEN** `lotan-server` records patrol checks, open incidents, Tier 1 remediations, outbound notifications, and runner connections across more than 32 distinct check names in one repository
- **THEN** all six `lotan.incident.*` instruments record accurate observations, check names beyond the per-repo cap aggregate under `"other"`, and no high-cardinality identifier attributes are emitted
