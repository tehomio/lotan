## ADDED Requirements

### Requirement: Hub Web UI Releases tab, RC qualification view, and `release-pipeline` SSE

The Hub Web UI SHALL expose a `Releases` repository tab (`/repos/:client/releases`) subscribed to `release-pipeline` SSE (`ChangeReleasePipeline`) with zero `hub.proto` changes. It SHALL render the active Release Plan risk and collision state, RC Qualification `ReleaseReadiness` attestation status (with admin Waive/Promote dialogs), Ring 0/1/2 soak state, and enriched `release-plan-approve`/`release-promote` cards, passing `mise run hubui:verify` WCAG 2.2 AA checks.

#### Scenario: Releases tab updates live on SSE and enforces confirmation on destructive/promotion actions

- **WHEN** `lotan-server` emits a `release-pipeline` SSE event after a qualification passes or a soak freezes the train
- **THEN** the Hub Web UI `Releases` screen refreshes plan, attestation, Golden Tier A/B summary, and ring state without a manual reload, requires confirmation dialogs for Promote/Freeze/Waive actions, and passes `mise run hubui:verify` with zero console or WCAG 2.2 AA violations
