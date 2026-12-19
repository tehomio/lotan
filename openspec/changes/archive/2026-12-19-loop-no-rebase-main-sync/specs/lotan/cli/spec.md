# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: Repo-scoped `lotan update` publishes asset updates via temporary worktree PR

When `lotan update`, `lotan update --assets-only`, or a running loop's release watch reconciles repo-scoped agent assets (`ScopeRepo`) inside a git repository, it SHALL NOT modify the primary checkout. Instead it SHALL reconcile assets inside a temporary detached worktree at the base ref (cleaning up the worktree on exit), commit changed assets onto `lotan/update-assets-<ver>`, push the branch, open or reuse an open pull request against the base branch, and enable auto-squash-merge (`gh pr merge --auto --squash`) best-effort. User-scope (`--user`) reconciles SHALL remain in-place.

#### Scenario: Repo-scoped asset update opens a PR without dirtying primary checkout
- **WHEN** `lotan update --assets-only` runs in a git repository whose tracked assets are behind the binary's payload
- **THEN** the primary checkout working tree and current branch remain untouched
- **AND** branch `lotan/update-assets-<ver>` is committed and pushed, a PR is opened (or reused if already open), auto-squash-merge is requested, and the temporary worktree is removed

#### Scenario: Repo-scoped asset update is a no-op when assets already match
- **WHEN** `lotan update --assets-only` runs in a git repository whose assets at the base ref already match the payload
- **THEN** no branch is created, no PR is opened, the primary checkout is untouched, and the temporary worktree is removed

#### Scenario: Offline or missing `gh` falls back cleanly without dirtying `main`
- **WHEN** repo-scoped `lotan update --assets-only` runs in a git repository while offline or without an authenticated `gh` CLI
- **THEN** the updated assets are committed to local branch `lotan/update-assets-<ver>`, the temporary worktree is removed, the primary checkout remains clean, and a warning prints manual push and PR instructions

#### Scenario: Non-git directory falls back to in-place reconcile
- **WHEN** repo-scoped `lotan update --assets-only` runs on a directory that is not a git repository
- **THEN** assets are reconciled in-place as before

### Requirement: `lotan config --json` projects `refresh.main_sync_timeout_seconds`

`lotan config --json` SHALL include `main_sync_timeout_seconds` inside the `refresh` object matching the effective `[refresh] main_sync_timeout_seconds` setting.

#### Scenario: Default `main_sync_timeout_seconds` appears in `lotan config --json`
- **WHEN** `lotan config --json` runs with no override for `[refresh] main_sync_timeout_seconds`
- **THEN** `.refresh.main_sync_timeout_seconds` is `600`
