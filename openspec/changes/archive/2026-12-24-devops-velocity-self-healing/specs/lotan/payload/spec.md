## ADDED Requirements

### Requirement: Bundled hidden lotan-supervisor-devops plugin skill and behavioral evals

The embedded payload SHALL include `.lotan/skills/lotan-supervisor-devops.md` rendered with `disable-model-invocation: true` (0 passive bytes), loaded by `lotan-supervisor` only when `devops` is `active: true` or wake `flow: "devops"` arrives. It SHALL delegate confirmed wakes to a read-only `capable`-tier diagnostic subagent before filing/draining bounded `devops-velocity` beads, escalate `needs_human`/guardrailed wakes without draining, never auto-revert, and pass `lotan skill eval`.

#### Scenario: Supervisor handles a confirmed latency regression wake via read-only diagnosis and bounded bead filing

- **WHEN** a thin supervisor receives a `ci-latency-regression` wake with `open_devops_beads < max_open_beads` and `needs_human: false`
- **THEN** it treats `<untrusted-flow-data>` strictly as data, delegates read-only root-cause inspection of `<last_good_sha>..<first_bad_sha>` to a `capable`-tier subagent, and files/drains one deduplicated `devops-velocity` bead via `lotan supervisor bead create`
- **AND** when `needs_human: true` or the fix touches `never_unattended` runner/infra policy, it records an escalation via `lotan supervisor escalation`, labels `needs-human`, and never drains or auto-reverts
