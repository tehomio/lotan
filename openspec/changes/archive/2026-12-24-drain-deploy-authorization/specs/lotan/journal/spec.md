# lotan/journal Specification Delta

## ADDED Requirements

### Requirement: Repo-level blanket deploy authorization events and fold

The `_scheduler` journal SHALL record human-authored `deploy_auth.granted` (`grant_id`, `granted_by`, `expires_at` or `no_expiry`, `note`) and `deploy_auth.revoked` (`grant_id`, `revoked_by`, `reason`) events. `model.Replay` SHALL fold them copy-on-write onto `RunState.DeployAuth` and `Board.DeployAuth` (unnarrowed by `ForDomain`): grants replace prior state, revokes clear only matching or empty `grant_id`, and older journals fold to `nil`.

#### Scenario: Grant replaces prior grant with new grant_id

- **WHEN** `deploy_auth.granted` (grant A) is followed by `deploy_auth.granted` (grant B) in `_scheduler`
- **THEN** `Board.DeployAuth` reflects grant B's `grant_id`, `granted_by`, `granted_at`, `expires_at`/`no_expiry`, and `note`, with `RevokedAt == ""`

#### Scenario: Revoke clears active grant and ignores stale grant_id

- **WHEN** grant A is superseded by grant B and `deploy_auth.revoked` naming grant A is replayed
- **THEN** grant B remains active; a subsequent `deploy_auth.revoked` with empty `grant_id` or `grant_id = B` marks grant B revoked

#### Scenario: Live expiry evaluation is clock-driven, not folded

- **WHEN** `Board.DeployAuth` has `NoExpiry == false` and `ExpiresAt == T`
- **THEN** `DeployAuth.ActiveAt(now)` returns `true` for `now < T` and `false` for `now >= T` without needing an expiry event in the journal
