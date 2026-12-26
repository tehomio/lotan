## ADDED Requirements

### Requirement: Server-mediated Vault triage and deploy pre-flight skill guidance

Bundled `lotan-supervisor-vault`, `lotan-supervisor-deploy`, `lotan-deploy`, and `lotan-supervisor` skills (and rendered adapters) SHALL use `lotan supervisor vault status|probe|seed` for supervisors and `lotan vault probe` in `prepare` for hub-leased deploy workers. They SHALL seed `missing` mechanical secrets, block deploy and file/link a prerequisite bead on `reader-missing`/`policy-denied`, escalate only for human applies or external secrets, and never emit secrets or tokens.

#### Scenario: Supervisor triages `409 vault-preflight-failed` without blind-retrying broken deploys

- **WHEN** `lotan supervisor deploy run` fails with `409 vault-preflight-failed` reporting `reader-missing` or `policy-denied`
- **THEN** `lotan-supervisor-deploy` and `lotan-supervisor-vault` direct the supervisor to block/defer the deploy bead, file or link a prerequisite policy/infra bead, avoid blind-retrying the deploy, and escalate only if human apply or a `human`-source secret is needed
