# shachar/worker Specification Delta

## REMOVED Requirements

### Requirement: Research panes never receive a pane model
**Reason**: Scheduler-dispatched Research panes now participate in N-provider headroom flipping and resolve `{model}` and `{effort}` from `[worker] research_persona`.
**Migration**: Configure `{model}` and `{effort}` in `[worker] research_command` (and optionally `[worker] research_persona`, defaulting to `"architect"`).

## MODIFIED Requirements

### Requirement: Build pane provider is chosen by headroom
In subscription billing mode, at every Build pane and scheduler-dispatched Research pane spawn, revive and resume, the scheduler SHALL choose the pane's provider among all N configured providers in `[usage] auth_keys` that are discovered, not halted, routable, and below their cap in live panes (counted from the provider each Build or Research run folded), taking the one with the lowest used percentage on its binding window (falling back to lowest used percentage ignoring cap if all eligible providers are at cap). Ties SHALL be broken by `[usage] auth_keys` order, and when no throttle order selects a provider the scheduler SHALL fall back to the first routable provider in `[usage] auth_keys`. In API billing mode, the provider SHALL be chosen as `API-mode Build pane provider` states.

#### Scenario: Lower usage wins
- **WHEN** a Build pane spawns, anthropic is at 60 % and openai-codex at 30 %, and both are below their caps
- **THEN** the pane starts on openai-codex with the persona's openai-codex route

#### Scenario: Tie goes to anthropic
- **WHEN** `[usage] auth_keys = ["anthropic", "openai-codex"]` and both providers are at 50 % and below their caps
- **THEN** the pane starts on anthropic because anthropic is first in `auth_keys`

#### Scenario: Tie between two providers breaks by auth_keys order
- **WHEN** `[usage] auth_keys = ["google-ai-ultra", "anthropic", "openai-codex"]` and `google-ai-ultra` and `anthropic` report identical used percentages below cap
- **THEN** the scheduler selects `google-ai-ultra`

#### Scenario: A full share is skipped
- **WHEN** openai-codex has the lower usage but already runs as many panes as its cap
- **THEN** the pane starts on the next eligible provider below cap

#### Scenario: Revive re-chooses
- **WHEN** a run that spawned on openai-codex is revived while openai-codex is halted
- **THEN** the revived pane starts on an eligible un-halted provider

#### Scenario: Research pane resolves model and effort from research_persona
- **WHEN** a scheduler-dispatched Research pane spawns with `[worker] research_command` containing `{model}` and `{effort}` and headroom selects `google-ai-ultra`
- **THEN** `{model}` and `{effort}` expand from `[worker] research_persona` (`architect` by default) bound to `google-ai-ultra`, without applying Build's `orchestratorFloor` check

### Requirement: API-mode Build pane provider
In API billing mode (`[usage] mode = "api"`), at every Build pane and scheduler-dispatched Research pane spawn, revive and resume whose command carries `{model}`, the scheduler SHALL start the pane on the first entry of the resolved `[usage] auth_keys` that can route the pane persona (else `auth_keys[0]`). The choice SHALL consult no usage level, cap, halt or live-pane count, and SHALL NOT read the board. Build's orchestrator floor applies to Build panes only.

#### Scenario: The first auth key routes the persona
- **WHEN** `[usage] mode` is `api`, `auth_keys` is `["openai-codex", "anthropic"]`, the active binding gives the orchestrator persona an openai-codex route and thinking level, and a Build pane spawns
- **THEN** the pane starts on openai-codex with that route

#### Scenario: The first auth key cannot route the persona
- **WHEN** `[usage] mode` is `api`, `auth_keys` is `["openai-codex", "anthropic"]` and the active binding has no openai-codex table
- **THEN** the pane falls back to the next routable `auth_keys` entry (`anthropic`)

#### Scenario: No usage state is consulted
- **WHEN** `[usage] mode` is `api`, `auth_keys` starts with openai-codex, the persona routes on it, and openai-codex already runs every live Build pane
- **THEN** the next Build pane still starts on openai-codex

#### Scenario: Research panes are unchanged
- **WHEN** `[usage] mode` is `api` and `[worker] research_command` carries no `{model}` placeholder
- **THEN** the Research pane spawns without expanding `{model}`

#### Scenario: API-mode pane uses first routable auth_keys entry
- **WHEN** `[usage] mode = "api"`, `[usage] auth_keys = ["google-ai-ultra", "anthropic"]`, and `[worker] research_command` carries `{model}`
- **THEN** Build and Research panes select `google-ai-ultra` when it can route the pane persona

#### Scenario: Subscription mode is unchanged
- **WHEN** `[usage] mode` is omitted and a Build pane spawns
- **THEN** its provider is chosen by headroom across configured providers in `auth_keys`

### Requirement: Same-family fallback is applied per pane worktree
At every Build pane and scheduler-dispatched Research pane spawn, revive and resume, the scheduler SHALL compute `cross_family` as `true` if and only if subscription throttle orders are active and at least one other discovered provider in `[usage] auth_keys` (different from the pane's provider) is not halted. Worktree `.pi/settings.same-family.json` file swapping is retired in favor of dynamic runtime reviewer routing in the Lotan Pi extension.

#### Scenario: Other family halted
- **WHEN** a Build pane spawns on anthropic and every other configured provider is halted
- **THEN** `run.spawned` carries `cross_family` false

#### Scenario: Cross-family returns on restart
- **WHEN** that run is revived after another configured provider recovers
- **THEN** `run.revived` carries `cross_family` true

#### Scenario: Research pane while the other family is halted
- **WHEN** the scheduler dispatches a Research pane while every other configured provider is halted
- **THEN** `run.spawned` carries `cross_family` false and the Research pane's chosen `provider`

#### Scenario: Three-provider fleet keeps cross_family true when one other provider is halted
- **WHEN** a pane spawns on `anthropic`, `openai-codex` is halted, and `google-ai-ultra` is discovered and not halted
- **THEN** `cross_family` is `true`

#### Scenario: Cross-family is false when all other providers are halted
- **WHEN** a pane spawns on `google-ai-ultra` and every other configured provider is halted or undiscovered
- **THEN** `cross_family` is `false`
