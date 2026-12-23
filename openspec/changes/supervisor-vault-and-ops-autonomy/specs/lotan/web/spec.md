## ADDED Requirements

### Requirement: Hub Web UI surfaces drain holds, wake health counters, and CI-brokered deploy tiers

`RepoPage` SHALL display a non-color-only hold badge and reason for drains with `hold_closeout = true` alongside `ConfirmDialog`-guarded admin Hold and Unhold controls. The Supervisors view (`Supervisors.tsx`) SHALL display per-supervisor wake delivery counters (`wakes_delivered`, `wakes_skipped`, `wakes_dropped`). Deploy approval cards and status views SHALL distinguish `never_blanket` high-blast adapters from routine blanket-eligible adapters and display CI-brokered `github_workflow` deploy job status. All views SHALL meet WCAG 2.2 AA with clean console output in dark and light themes.

#### Scenario: Admin toggles drain hold and inspects supervisor wake counters in Hub UI

- **WHEN** an admin opens `RepoPage` for a repo with a held drain and opens the Supervisors view (`Supervisors.tsx`)
- **THEN** the drain renders its hold badge and reason with a confirmed Unhold control, the Supervisors view displays delivered/skipped/dropped wake counts, and Playwright + axe-core WCAG 2.2 AA passes with zero console errors
