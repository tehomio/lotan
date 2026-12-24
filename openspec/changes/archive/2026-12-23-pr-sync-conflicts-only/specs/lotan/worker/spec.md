# lotan/worker Specification Delta

## MODIFIED Requirements

### Requirement: Build `merged-pr` and epic closeout squash-merge directly when mergeable and use merge-only sync when required

Build `merged-pr` (`.beads/formulas/lotan-build*.formula.toml`) and epic closeout (`internal/supervisorflows/closeout.go`) SHALL NOT require rebasing onto `origin/main` or force-pushing (`--force-with-lease`). When GitHub reports the PR `MERGEABLE` and not `DIRTY` (including `CLEAN` and `BEHIND`), they SHALL squash-merge directly without syncing. Only when GitHub reports `CONFLICTING` or `DIRTY` SHALL they sync via `git merge` (never `git rebase`) and push normally.

#### Scenario: Mergeable PR behind `main` without up-to-date branch protection squash-merges directly

- **WHEN** a PR has green CI and GitHub reports `mergeable == "MERGEABLE"` with `mergeStateStatus == "CLEAN"` or `mergeStateStatus == "BEHIND"` even though `main` has newer commits
- **THEN** Build `merged-pr` and epic closeout squash-merge directly without syncing or force-pushing

#### Scenario: Conflicting or `BEHIND` PR syncs with `merge` and escalates merge conflicts

- **WHEN** GitHub reports `CONFLICTING` or `DIRTY` on an epic closeout PR (never on `BEHIND` alone)
- **THEN** epic closeout runs `git merge --no-edit <base>` (aborting via `git merge --abort` and emitting `merge-conflict` on conflict) and pushes with a normal fast-forward push on clean merge
