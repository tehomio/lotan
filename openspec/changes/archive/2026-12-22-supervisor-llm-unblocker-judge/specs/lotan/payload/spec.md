# lotan/payload Specification Delta

## ADDED Requirements

### Requirement: Bundled thin-mode supervisor skills implement active LLM unblocker and judge parity

The six bundled supervisor skills (`lotan-supervisor`, `unblock`, `deploy`, `closeout`, `alerts`, `vault`) SHALL verify wakes and worker questions via an isolated read-only `capable`-tier diagnostic subagent (read-only host tools, Hub read verbs, and ACP MCPs; zero mutations or secret reads), execute all mutations via governed server verbs, apply the 3-way judge, and manage `"triaging"` SLAs.

#### Scenario: Supervisor verifies a false worker claim, files and drains root-cause fix beads, and suppresses operator paging

- **WHEN** a thin supervisor receives a worker `lotan ask` or `deploy-failed` wake claiming a missing Vault secret while live evidence shows the secret exists and a repository config/image bug caused the failure
- **THEN** the supervisor delegates read-only diagnosis, does not echo the unverified claim to the operator, files and drains deduplicated bug fix bead(s), wires `--dep <fix>:blocks` and parks the blocked bead, answers the worker, and resolves or parks the `"triaging"` escalation without paging the operator
