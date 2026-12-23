# lotan/web Specification Delta

## MODIFIED Requirements

### Requirement: Inverted per-repository release-train controls and actionable held PR list

`RepoPage` SHALL display `ReleaseTrainPanel` with inverted controls (`Patch-only (default)` ↔ `Enter capability mode` / `Return to patch-only`), separate `Deploy hold` and `Release hold` switches, and a held/human-gated PR list with GitHub links, hold reasons, CI & sync/conflict badges (neutral `Behind <base>`), manual `Update branch`, and modal-confirmed `Merge` (enabled for green `MERGEABLE` PRs including `BEHIND`, disabled with reason on pending/failing CI or conflict/block), verified by `mise run hubui:verify`.

#### Scenario: ReleaseTrainPanel shows inverted controls and actionable held PRs

- **WHEN** an operator views a hub-managed repository in `patch-only` mode with a held `feat:` PR and a held Major Release Please PR
- **THEN** `ReleaseTrainPanel` displays `Patch-only (default)`, an `Enter capability mode` button, separate `Deploy hold` and `Release hold` checkboxes, and both held PRs with GitHub links, CI & sync/conflict badges (`Behind <base>` in neutral tone), `Update branch`, and `Merge` (opening an accessible confirmation dialog before posting `override: true` for green `MERGEABLE` PRs including `BEHIND`, or disabled with a clear reason while CI is pending/failing or the branch is conflicting/blocked)

### Requirement: Per-repository Dependencies tab for pending dependency updates

`RepoPage` SHALL include a dedicated `Dependencies` tab (`/repos/:client/dependencies`) with a live count badge listing pending dependency-update PRs with semver bump kind (`major`/`minor`/`patch`/`digest`), draft badge, CI and mergeability/behind state (`Behind <base>` in neutral informational tone without disabling `Merge`), safe GitHub links, and admin `Merge` & `Update branch` buttons, passing `mise run hubui:verify` (WCAG 2.2 AA and zero console errors).

#### Scenario: Dependencies tab renders count badge, semver bumps, and admin controls with WCAG 2.2 AA compliance

- **WHEN** a hub-managed repository has pending Renovate and Dependabot PRs and the operator opens `/repos/:client/dependencies`
- **THEN** the `Dependencies` tab displays a live count badge and lists each PR with its semver bump kind (`major`/`minor`/`patch`/`digest`), draft badge, CI and mergeability/behind state (with `Behind <base>` in neutral tone and `Merge` enabled when green and `MERGEABLE`), GitHub link, and manual `Merge` and `Update branch` controls, passing `mise run hubui:verify` with zero console errors and zero serious/critical WCAG 2.2 AA violations
