# lotan/web Specification Delta

## ADDED Requirements

### Requirement: Inverted per-repository release-train controls and actionable held PR list

`RepoPage` SHALL display `ReleaseTrainPanel` with inverted controls (`Patch-only (default)` ↔ `Enter capability mode` / `Return to patch-only`), separate emergency `Deploy hold` and `Release hold` switches, and a prominent held/human-gated PR list with safe GitHub links, hold reasons, CI & sync/conflict badges, manual `Update branch`, and direct `Merge` (disabled with clear reason unless green and mergeable, confirmed via accessible modal), verified by `mise run hubui:verify`.

#### Scenario: ReleaseTrainPanel shows inverted controls and actionable held PRs

- **WHEN** an operator views a hub-managed repository in `patch-only` mode with a held `feat:` PR and a held Major Release Please PR
- **THEN** `ReleaseTrainPanel` displays `Patch-only (default)`, an `Enter capability mode` button, separate `Deploy hold` and `Release hold` checkboxes, and both held PRs with GitHub links, CI & sync/conflict badges, `Update branch`, and `Merge` (opening an accessible confirmation dialog before posting `override: true`, or disabled with a clear reason while CI is pending/failing or the branch is behind/conflicting)

### Requirement: Per-repository Dependencies tab for pending dependency updates

`RepoPage` SHALL include a dedicated `Dependencies` tab (`/repos/:client/dependencies`) with a live count badge listing pending dependency-update PRs with semver bump kind (`major`/`minor`/`patch`/`digest`), draft badge, CI and mergeability/behind state, safe GitHub links, and admin `Merge` & `Update branch` buttons, passing `mise run hubui:verify` (WCAG 2.2 AA and zero console errors).

#### Scenario: Dependencies tab renders count badge, semver bumps, and admin controls with WCAG 2.2 AA compliance

- **WHEN** a hub-managed repository has pending Renovate and Dependabot PRs and the operator opens `/repos/:client/dependencies`
- **THEN** the `Dependencies` tab displays a live count badge and lists each PR with its semver bump kind (`major`/`minor`/`patch`/`digest`), draft badge, CI and mergeability/behind state, GitHub link, and manual `Merge` and `Update branch` controls, passing `mise run hubui:verify` with zero console errors and zero serious/critical WCAG 2.2 AA violations
