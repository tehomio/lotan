# shachar/payload Specification Delta

## ADDED Requirements

### Requirement: Zero-commit stealth asset and tracker resolution
When `[repo] mode = "stealth"` (or `mode = "auto"` without `.shachar/`), Shachar SHALL resolve core assets from `~/.shachar/user-assets/`, render adapters (rewriting core pointers to absolute `<CoreRoot>/.shachar/...` paths) and synthesized `.pi/settings.json` under `~/.shachar/repos/<key>/rendered/`, store externalized `bd` state under `tracker/.beads/`, and store OpenSpec under `openspec/` with zero checkout writes.

#### Scenario: Stealth initialization leaves repository working tree untouched
- **WHEN** `shachar init --stealth --yes` runs on a clean git repository containing no `.shachar/`, `.agents/`, `.beads/`, or `.pi/`
- **THEN** `git status --porcelain` remains empty, core assets exist under `~/.shachar/user-assets/`, rendered adapters with valid absolute pointers and synthesized `.pi/settings.json` exist under `~/.shachar/repos/<key>/rendered/`, and `bd -C ~/.shachar/repos/<key>/tracker status` succeeds

### Requirement: Three-layer overlays with opt-in `append` and `override` modes
`internal/overlay` and `internal/adapters` SHALL compose `~/.shachar/overlay/` → `.agents/overlay/` → `~/.shachar/repos/<key>/overlay/`. Entries default to `mode = "add"` (refusing shadowing); opt-in `mode = "append"` (skills, workflows, personas) and `mode = "override"` (skills, workflows, personas, formulas) SHALL inline composed bodies at render time. `scripts` stay `add`-only; committed overlays SHALL NOT remove `edit`/`write` exclusions from core `role == "review"` personas.

#### Scenario: Global and home-local append addenda compose in layer order
- **WHEN** `~/.shachar/overlay/` appends an enterprise checklist to `review-senior-engineer` (`mode = "append"`) and `~/.shachar/repos/<key>/overlay/` appends repo-specific criteria (`mode = "append"`)
- **THEN** the rendered `review-senior-engineer` adapter inlines the core body followed by the global addendum and then the home-local addendum

#### Scenario: Untrusted repo overlay cannot grant write tools to read-only review personas
- **WHEN** a committed `.agents/overlay/overlay.toml` declares `mode = "override"` for any core persona with `role == "review"` in `adapter.toml` omitting `edit`/`write` from `exclude_tools`
- **THEN** `adapters.RenderRepo` refuses the overlay with an overlay refusal error

### Requirement: Functional debranding and posture-aware core assets
Core personas, skills, workflows, formulas, and `blast_radius.py` SHALL contain no hardcoded Tevel homelab repository paths (`repos/tehomio/tevel`), solo-homelab scope assumptions, or mandatory Vault renewal requirements, and SHALL read lifecycle `review.stance`, `review.rounds`, `review.extra_personas`, `hooks`, `ready_for_review`, and `SHACHAR_GIT_*` policy at runtime while preserving current pragmatic defaults when unset.

#### Scenario: Core scripts and skills operate on arbitrary non-Tevel repositories
- **WHEN** `blast_radius.py` runs on a repository with no `.agents/blast-radius.toml` and no matching `lifecycle.security_trigger`
- **THEN** it reports `"dangerous": false` without flagging Tevel-specific homelab paths
