# lotan/worker Specification Delta

## MODIFIED Requirements

### Requirement: Worker-pane lotan-deploy enforces live blanket deploy authorization and deploy_hold

At `lotan-deploy` step 2 (`approve`), workers SHALL query `lotan drain deploy-auth --json` live: stop immediately when `deploy_hold` is true; when `effective` is true, post the rollout plan, record a `supervisor_deploy_approval` attestation (`decided_by: "blanket"` + grant fields), waive step-2 `lotan ask` (including a `dangerous` `blast_radius`, but never for a bead carrying a `never_unattended` token or labelled `needs-human` or `needs-spec` (including the `:<x>` forms), and never for a deploy naming no bead, which asks), and continue to step 3; otherwise fail closed to `lotan ask`. Neither a blanket grant nor an attestation overrides the default-branch rule.

#### Scenario: Mid-window revocation forces human ask on running worker pane

- **WHEN** a worker pane enters `lotan-deploy` step 2 (even with an earlier blanket bead attestation) after the operator revokes the repo's blanket grant
- **THEN** `lotan drain deploy-auth --json` returns `effective: false` and the worker calls `lotan ask` instead of executing unattended

#### Scenario: Deploy hold blocks worker execution and step-3 attended actions still ask

- **WHEN** `deploy_hold` is `true` on an otherwise authorized repo, OR step 3 hits a genuinely attended manual VM/OIDC/hardware command
- **THEN** `deploy_hold` stops the deploy immediately without executing, and genuinely attended step-3 commands still pause via `lotan ask`

#### Scenario: Hub worker sandbox exposes live deploy-auth mirror read-only without server tokens

- **WHEN** `[worker.sandbox]` (`bwrap` or `sandbox-exec`) wraps a hub-worker pane
- **THEN** `<StateDir>/hub-state` is mounted read-only inside the sandbox, `server.token` and `admin_token_file` remain masked, and host `hubclient` atomic updates to `<StateDir>/hub-state/deploy-auth.json` are immediately visible inside the sandbox while writes fail with `EROFS`/`EPERM`
