# shachar/harness Specification

## Purpose

Defines how Shachar interoperates with unmodified stock Pi extensions and how its Lotan extension provides user-scope telemetry and subscription status without independently querying usage services.

## Requirements

### Requirement: Harness extensions are used unpatched

The supported setup SHALL use publisher-released harness extensions without runtime patches. Shachar and repository onboarding SHALL NOT apply, ship for use, install or modify stock extensions or their settings. Historical PR evidence is not an installer. Automatic stock quota probing SHALL be off independently of stock token keeping. Manual stock subscription diagnostics remain available where supported.

#### Scenario: Setup has no stock extension step of its own
- **WHEN** repository onboarding runs with or without stock extensions already present
- **THEN** no step applies or checks a patch or marker, rewrites stock settings, or requires a minimum extension version
- **AND** unrelated setup steps are preserved, with tracker setup still last

#### Scenario: Manual usage remains distinct from background support
- **WHEN** stock Pi uses the supported non-quota-based rotation with automatic quota/statusbar probes disabled and an operator invokes a supported manual diagnostic
- **THEN** the manual diagnostic works without introducing automatic quota probes or disabling the stock token keeper

### Requirement: Stock pi-subagents behaviours relied on

The suite SHALL use unpatched pi-subagents provider overrides and background-only binding delivery. On child launch, overrides for the parent's active provider SHALL merge over general overrides. Other per-worktree routing variants SHALL use settings replacement, not extension modification.

#### Scenario: Provider overrides follow the parent's active provider
- **WHEN** a parent whose active provider has an `agentOverridesByProvider` entry launches a subagent
- **THEN** the child's model and thinking come from that entry merged over `agentOverrides`

#### Scenario: Telemetry bindings reach only background children
- **WHEN** Pi launches a background child and a foreground child with the `tevel-telemetry/1` binding
- **THEN** only the background child receives `PI_SUBAGENT_EXTENSION_BINDINGS` carrying it

#### Scenario: No pi-subagents patch exists
- **WHEN** the supported setup and shipped harness assets are examined at review
- **THEN** neither modifies or wraps installed pi-subagents files

### Requirement: Lotan replaces the user telemetry extension

Shachar SHALL ship one user-scope Lotan extension instead of `tevel-telemetry`, preserving existing spans, redaction and `tevel-telemetry/1` delivery. Clean install and supported upgrades SHALL enable only Lotan; upgrades SHALL preserve recoverable legacy originals and leave unrecognized conflicts intact for an attended repair.

#### Scenario: Recognized legacy installation upgrades
- **WHEN** user asset reconciliation encounters a recognized legacy telemetry bundle
- **THEN** it moves that copy outside extension discovery before enabling Lotan
- **AND** a repeat is a no-op and unrelated extensions and runtime state are untouched

#### Scenario: Unknown conflicts do not gain a second bundle
- **WHEN** the legacy path is unsafe or its contents are unrecognized
- **THEN** reconciliation leaves it intact, refuses to activate a new copy and reports how to resolve the conflict

#### Scenario: Verification remains read-only and scope-specific
- **WHEN** an operator checks installed assets
- **THEN** shachar verify --user reports bundle drift without changing disk; repo verification does not inspect the Pi user install
- **AND** neither check consults a stock extension version or a usage source

### Requirement: Interactive Lotan usage status

Lotan SHALL show usage for both rotations from ~/.shachar/usage.json in any interactive Pi session, including outside a workspace and without telemetry. It SHALL match the live public session selection uniquely, display that member first and keep remaining rotation order. The display SHALL use only the private snapshot for usage: no provider call, auth read or refresh, extension-state lookup or Shachar subprocess. It SHALL compose with the Pi UI without replacing stock controls. When the snapshot does not exist, because opening ~/.shachar or opening usage.json inside it fails with the path absent (ENOENT), Lotan SHALL clear its lotan status entry and render no usage text; it SHALL decide this again at every refresh, and it SHALL read no Shachar configuration to decide it.

#### Scenario: Account switches with the same model ID
- **WHEN** stock Pi switches provider/account selection without changing the model ID
- **THEN** the uniquely matched new account is shown first in that session only
- **AND** other members keep stable order and other sessions keep their own selection

#### Scenario: Usage or active identity cannot be established
- **WHEN** a valid snapshot cannot be matched uniquely to the current selection
- **THEN** both rotations are shown with no active marker; stale and unavailable states are explicit and missing windows never display as zero
- **AND** a snapshot that exists but is unsafe, unsupported, invalid, expired, oversize, changed during the read or without rows, a ~/.shachar that is not a directory or is a symbolic link, and an unsupported platform instead show usage unavailable without guessing identity or displaying prior data as current

#### Scenario: Snapshot does not exist
- **WHEN** ~/.shachar or ~/.shachar/usage.json does not exist, as in API billing mode where nothing writes the snapshot
- **THEN** Lotan clears its lotan status entry and renders no usage text, neither usage unavailable nor any row
- **AND** a snapshot that appears later is rendered at the next refresh, and one that disappears hides the footer again at the next refresh

#### Scenario: Snapshot left by earlier subscription use
- **WHEN** a snapshot written under subscription billing mode remains after the mode becomes API
- **THEN** Lotan renders it while it is valid and shows usage unavailable once it expires, because it reads no Shachar configuration

### Requirement: Clean stock readiness and attended rollout

Readiness requires positive repository smoke in an isolated temporary home with unmodified published Pi and stock extensions, synthetic identities and controlled usage transports. The repository result does not authorize a live install, migration or rollout and does not substitute for separately attended requester confirmation. Consolidation SHALL require both the positive repository result and the attended checkpoint.

#### Scenario: The merged candidate passes real stock smoke
- **WHEN** repository verification exercises clean and upgraded installations
- **THEN** it observes a single Lotan load, preserved telemetry and background binding, managed and unmanaged interactive sessions, both rotations and same-model switching, stale and missing data, real controlled writer and manual usage requests, no competing automatic stock or Lotan quota requests, snapshot-only followers, and subscription-disabled isolation
- **AND** skips, version checks and checked-in configuration assertions cannot stand in for those observations

#### Scenario: The machine checkpoint is not yet confirmed
- **WHEN** repository smoke is green but the requester has not confirmed the attended machine checkpoint
- **THEN** the machine is not reported ready and consolidation does not archive the change
- **AND** the handoff describes preview, stopped loops, conflict refusal, preservation of originals and recoverable rollback

### Requirement: Lotan offers user-scope `context-*` and `frontier-research-update` wrappers outside repository installs

Outside a repository install, Lotan SHALL offer every valid user-scope wrapper installed under `.shachar/pi-resources/skills/` for `shachar-context-{author,create,audit,test,eval}` and `shachar-frontier-research-update`, preserving each wrapper's `disable-model-invocation` frontmatter so only `shachar-context-author` is passively advertised alongside `shachar-skill-author` and `shachar-persona-author`.

#### Scenario: Non-repository session advertises only the three lifecycle routers

- **WHEN** a Pi session starts outside a Shachar repository install with a valid user-scope install
- **THEN** Lotan exposes `shachar-skill-author`, `shachar-persona-author`, and `shachar-context-author` passively, while keeping `shachar-context-{create,audit,test,eval}` and `shachar-frontier-research-update` available only on explicit invocation
