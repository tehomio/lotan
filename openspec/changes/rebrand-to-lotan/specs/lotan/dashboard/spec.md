## ADDED Requirements

### Requirement: Two-step fleet dashboard namespace migration (`tevel_*` -> OR-queries -> `lotan_*`)
The fleet Grafana dashboard SHALL migrate without blinding live panels or alerts by applying `tevel_*` OR `lotan_*` queries before flipping `[telemetry] namespace = "lotan"`, verifying live `lotan_*` panels, and retiring `tevel_*` branches with UID `lotan-fleet` before Contract deploys. All Terraform applies SHALL run on self-hosted runners.

#### Scenario: Dashboard preserves continuity across the `namespace` flip
- **WHEN** the dashboard carries OR-queries for `tevel_*` and `lotan_*` (`tevel_shachar_version` OR `lotan_version`) and the fleet flips `[telemetry] namespace` from `"tevel"` to `"lotan"`
- **THEN** every fleet panel and alert continues rendering live data without a gap across the transition
