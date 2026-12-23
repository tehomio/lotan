## ADDED Requirements

### Requirement: The Releases tab shows the running release

The Releases tab SHALL show the run's steps, attempt, soak signals against the baseline and lagging hosts, updated live. The plan approval card SHALL list companion pull requests, operator steps and host settings, and SHALL state for every Terraform root that any planned change will be applied, including deletions.

#### Scenario: Approving a plan with a Terraform root

- **WHEN** an admin opens the approval card of a plan that names `tevel/tf/vault-prod`
- **THEN** the card names the root and shows the deletion warning in text before the approve button
