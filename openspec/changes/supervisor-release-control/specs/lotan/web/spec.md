## ADDED Requirements

### Requirement: The Releases tab shows the running release

The Releases tab SHALL show the run's steps, attempt, soak signals against the baseline and lagging hosts, updated live. The plan approval card SHALL list companion pull requests, operator steps and host settings, and SHALL state for every Terraform root that any planned change will be applied, including deletions.

#### Scenario: Approving a plan with a Terraform root

- **WHEN** an admin opens the approval card of a plan that names `tevel/tf/vault-prod`
- **THEN** the card names the root and shows the deletion warning in text before the approve button

## MODIFIED Requirements

### Requirement: Dangerous actions need a recent sign-in
Token administration, terminal start and attach, deploy, rollback, merge, waiver, approving any card (including approval of release
contents), supervisor messages and control, an admin's escalation answer, release-owner changes, bead edits (create, update, close),
release-run resume and release step confirm SHALL require a sign-in within a configured recent period for OIDC sessions.

#### Scenario: Stale sign-in
- **WHEN** an `admin` who signed in two hours ago starts a terminal
- **THEN** the hub answers `403` with `step-up-required` and starts nothing, and the action succeeds after signing in again
