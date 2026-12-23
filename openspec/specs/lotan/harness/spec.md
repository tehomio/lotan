# lotan/harness Specification

## Purpose

Defines how Lotan interoperates with unmodified stock Pi extensions and how its Lotan extension provides user-scope telemetry and subscription status without independently querying usage services.

## Requirements

### Requirement: Harness extensions are used unpatched

The supported setup SHALL use publisher-released harness extensions without runtime patches. Lotan and repository onboarding SHALL NOT apply, ship for use, install or modify stock extensions or their settings. Historical PR evidence is not an installer. Automatic stock quota probing SHALL be off independently of stock token keeping. Manual stock subscription diagnostics remain available where supported.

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
- **WHEN** Pi launches a background child and a foreground child with the `lotan-telemetry/1` binding
- **THEN** only the background child receives `PI_SUBAGENT_EXTENSION_BINDINGS` carrying it

#### Scenario: No pi-subagents patch exists
- **WHEN** the supported setup and shipped harness assets are examined at review
- **THEN** neither modifies or wraps installed pi-subagents files

### Requirement: Lotan replaces the user telemetry extension

Lotan SHALL ship one user-scope Lotan extension instead of `lotan-telemetry`, preserving existing spans, redaction and `lotan-telemetry/1` delivery. Clean install and supported upgrades SHALL enable only Lotan; upgrades SHALL preserve recoverable legacy originals and leave unrecognized conflicts intact for an attended repair.

#### Scenario: Recognized legacy installation upgrades
- **WHEN** user asset reconciliation encounters a recognized legacy telemetry bundle
- **THEN** it moves that copy outside extension discovery before enabling Lotan
- **AND** a repeat is a no-op and unrelated extensions and runtime state are untouched

#### Scenario: Unknown conflicts do not gain a second bundle
- **WHEN** the legacy path is unsafe or its contents are unrecognized
- **THEN** reconciliation leaves it intact, refuses to activate a new copy and reports how to resolve the conflict

#### Scenario: Verification remains read-only and scope-specific
- **WHEN** an operator checks installed assets
- **THEN** lotan verify --user reports bundle drift without changing disk; repo verification does not inspect the Pi user install
- **AND** neither check consults a stock extension version or a usage source

### Requirement: Interactive Lotan usage status
Lotan SHALL show usage from `~/.lotan/usage.json` (accepting N provider rotations with `rotations.length >= 1` plus optional `antigravity` Gemini buckets) in any interactive Pi session, including outside a workspace and without telemetry. It SHALL match the live public session selection uniquely, highlight `G:` as `*G:` when the active model provider is `google-ai-ultra`, when `google-ai-ultra` fallback is active label the Gemini segment `G(agy):` (highlighted `*G(agy):` when the pane's logical provider is `google-ai-ultra`), and use only private files under `~/.lotan` without provider calls, auth reads, or Lotan subprocesses. When `~/.lotan` or `usage.json` does not exist (`ENOENT`), Lotan SHALL clear its status entry and render no usage text.

#### Scenario: Account switches with the same model ID
- **WHEN** stock Pi switches provider/account selection without changing the model ID
- **THEN** the uniquely matched new account is shown first in that session only
- **AND** other members keep stable order and other sessions keep their own selection

#### Scenario: Usage or active identity cannot be established
- **WHEN** a valid snapshot cannot be matched uniquely to the current selection
- **THEN** rotations are shown with no active marker; stale and unavailable states are explicit and missing windows never display as zero
- **AND** an unsafe, unsupported, invalid, expired, oversize, changed, or empty snapshot shows usage unavailable without guessing identity or displaying prior data as current

#### Scenario: Snapshot does not exist
- **WHEN** `~/.lotan` or `~/.lotan/usage.json` does not exist, as in API billing mode where nothing writes the snapshot
- **THEN** Lotan clears its lotan status entry and renders no usage text, neither usage unavailable nor any row
- **AND** a snapshot that appears later is rendered at the next refresh, and one that disappears hides the footer again at the next refresh

#### Scenario: Snapshot left by earlier subscription use
- **WHEN** a snapshot written under subscription billing mode remains after the mode becomes API
- **THEN** Lotan renders it while it is valid and shows usage unavailable once it expires, because it reads no Lotan configuration

#### Scenario: Statusline highlights Gemini segment on google-ai-ultra
- **WHEN** the active Pi session model provider is `google-ai-ultra` and `~/.lotan/usage.json` contains fresh `antigravity` Gemini buckets
- **THEN** the Lotan statusline highlights the `G:` segment as active (`*G:`)

#### Scenario: Statusline shows G(agy) indicator during fallback
- **WHEN** `google-ai-ultra` fallback is active on a latched `google-ai-ultra` Build pane and `~/.lotan/usage.json` contains fresh `antigravity` Gemini buckets
- **THEN** the Lotan statusline renders `*G(agy):` for the Gemini quota segment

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

Outside a repository install, Lotan SHALL offer every valid user-scope wrapper installed under `.lotan/pi-resources/skills/` for `lotan-context-{author,create,audit,test,eval}` and `lotan-frontier-research-update`, preserving each wrapper's `disable-model-invocation` frontmatter so only `lotan-context-author` is passively advertised alongside `lotan-skill-author` and `lotan-persona-author`.

#### Scenario: Non-repository session advertises only the three lifecycle routers

- **WHEN** a Pi session starts outside a Lotan repository install with a valid user-scope install
- **THEN** Lotan exposes `lotan-skill-author`, `lotan-persona-author`, and `lotan-context-author` passively, while keeping `lotan-context-{create,audit,test,eval}` and `lotan-frontier-research-update` available only on explicit invocation

### Requirement: Dynamic N-provider cross-family reviewer routing
The Lotan Pi extension SHALL register `shachar-review-<provider>-<persona>` agents for canonical and `add`-mode overlay review personas, resolving `reviewerBindings` across `cwd`, `$LOTAN_RENDERED_ROOT`, and `$PI_CODING_AGENT_DIR` and personas across `.agents/agents/`, `.pi/agents/`, `$LOTAN_RENDERED_ROOT`, and `$PI_CODING_AGENT_DIR/agents/lotan/`. Review calls SHALL route to the healthiest non-self provider in `~/.lotan/usage.json`, else same-family.

#### Scenario: Review call routes to healthiest other provider in a 3-provider fleet
- **WHEN** a pane runs on `anthropic`, `google-ai-ultra` is available at 30% used, and `openai-codex` is available at 65% used
- **THEN** a `subagent` call to `review-senior-engineer` is rewritten to `shachar-review-google-ai-ultra-review-senior-engineer`

#### Scenario: Review call falls back to same-family when all other providers are halted
- **WHEN** a pane runs on `google-ai-ultra` and both `anthropic` and `openai-codex` are halted or unavailable in `~/.lotan/usage.json`
- **THEN** a `subagent` call to `review-senior-engineer` is rewritten to `shachar-review-google-ai-ultra-review-senior-engineer`

#### Scenario: User-scope Pi session falls back to `$PI_CODING_AGENT_DIR` when repo settings are absent
- **WHEN** a Pi session runs outside a repository (no `.pi/settings.json` or `.agents/agents/` under `cwd` and no `LOTAN_RENDERED_ROOT`) while `$PI_CODING_AGENT_DIR/settings.json` carries `subagents.reviewerBindings` and `$PI_CODING_AGENT_DIR/agents/lotan/` carries canonical personas
- **THEN** the Lotan Pi extension registers `shachar-review-<provider>-<persona>` runtime agents from `$PI_CODING_AGENT_DIR/settings.json` and `$PI_CODING_AGENT_DIR/agents/lotan/`

### Requirement: Lotan harness extension private paths and CLI lookups
The Lotan Pi and Antigravity extension (source under `.lotan/harness/lotan/`) SHALL read `~/.lotan/usage.json` under `O_NOFOLLOW`, resolve `lotan` on `PATH`, use external agent prefix `lotan-agy-`, and read `LOTAN_*` harness env vars, with no `~/.shachar/usage.json`, `shachar`, `shachar-agy-`, or `TEVEL_*`/`SHACHAR_*` fallbacks.

#### Scenario: Extension reads only `~/.lotan/usage.json`
- **WHEN** `~/.lotan/usage.json` is absent and `~/.shachar/usage.json` exists
- **THEN** the extension does not read `~/.shachar/usage.json` and renders the usage footer without usage data

### Requirement: Lotan harness extension telemetry identity and subagent bindings
The Lotan harness extension SHALL emit `lotan.*` attributes and metrics, `lotan.version`, `service.name="lotan"`, `service.namespace="lotan"`, the sink directory `<tmp>/lotan-telemetry-<uid>`, and `PI_SUBAGENT_EXTENSION_BINDINGS` key `"lotan-telemetry/1"` carrying `lotan_version`, with no namespace toggle and no `"tevel-telemetry/1"` reader.

#### Scenario: Background subagent child accepts the `"lotan-telemetry/1"` binding
- **WHEN** a parent session launches a background subagent
- **THEN** `PI_SUBAGENT_EXTENSION_BINDINGS` carries `"lotan-telemetry/1"` with `lotan_version` and the child attaches to the parent trace and usage sink

### Requirement: Supervisor runtime context windowing in the Lotan Pi extension
When `LOTAN_SUPERVISOR_RUNTIME=1` is present in the harness process environment, the Lotan Pi extension SHALL cancel built-in lossy auto-compaction in `session_before_compact` and SHALL apply chunked turn-boundary context trimming in `context`: messages at or below the configured high watermark SHALL pass through unmodified, and messages above the high watermark SHALL drop the oldest contiguous completed turns down to the target watermark without splitting tool call/result pairs while pinning system instructions, active skills, and the compact operational state snapshot. When `LOTAN_SUPERVISOR_RUNTIME` is unset or not `"1"`, these handlers SHALL be no-ops.

#### Scenario: Interactive and worker sessions are unaffected
- **WHEN** Pi loads the Lotan extension without `LOTAN_SUPERVISOR_RUNTIME=1`
- **THEN** `session_before_compact` is not cancelled and `context` messages are not modified

#### Scenario: Over-watermark supervisor turn trims in a single chunk without splitting tool calls
- **WHEN** `LOTAN_SUPERVISOR_RUNTIME=1` is set and outgoing messages exceed the high watermark
- **THEN** the extension drops oldest completed turns until at or below the target watermark, preserves the pinned system/skills/state prefix and intact tool call/result pairs, and leaves subsequent turns below the high watermark unmodified

### Requirement: Telemetry-independent google-ai-ultra 429 detection
The Lotan Pi extension SHALL register a telemetry-independent `message_end` listener that inspects assistant error responses on `google-ai-ultra`. On an HTTP 429 matching monthly/quota exhaustion it SHALL immediately latch `~/.lotan/agy-fallback.json` (`source: "auto"`, `reason: "quota-exhausted"`, `expiresAtMs` at `00:00 UTC` on the 1st of the next calendar month); on generic HTTP 429s it SHALL record timestamps within a 5-minute window and latch (`reason: "consecutive-429"`) on the second consecutive 429. A non-error `google-ai-ultra` assistant message while inactive SHALL clear the recent 429 window. All file operations SHALL be bounded, private (`0600` in `0700` `~/.lotan`), and never-fatal.

#### Scenario: Pi session detects monthly quota exhaustion 429 without telemetry configured
- **WHEN** telemetry is disabled and a Pi session receives a `google-ai-ultra` `message_end` with `stopReason: "error"` and `errorMessage` containing `429` and `monthly quota exceeded`
- **THEN** the extension atomically writes `~/.lotan/agy-fallback.json` with `active: true`, `source: "auto"`, and `reason: "quota-exhausted"` without throwing

### Requirement: Fallback subagent delegation via antigravity_delegate
When `launch.mjs` and a discoverable `agy-<persona>.md` are present, the Lotan Pi extension SHALL register `lotan-agy-<persona>` `external-cli` agents for eligible personas. While fallback is active (`agy_fallback: true` or active `~/.lotan/agy-fallback.json`), `anthropic` panes SHALL keep builds on Pi/Claude and route reviews to `lotan-agy-*` (else same-family Claude); latched `google-ai-ultra` panes SHALL route delegable builds to `lotan-agy-*` (`LOTAN_AGY_TASK_V2:` base64url) and reviews to native Claude. Ineligible or >16 KiB calls SHALL stay on Pi/Claude.

#### Scenario: Latched google-ai-ultra Build pane delegates build subagent to agy and reviews on Claude
- **WHEN** a Build pane was spawned with `provider: "google-ai-ultra"` and `agy_fallback: true` (Claude orchestrator), `agy-mid-engineer.md` is discoverable, and `agy` Gemini quota is available
- **THEN** a `subagent` call to `mid-engineer` is rewritten to `lotan-agy-mid-engineer` with a `LOTAN_AGY_TASK_V2:` base64url task, and a `subagent` call to `review-senior-engineer` is rewritten to `shachar-review-anthropic-review-senior-engineer`

#### Scenario: Anthropic Build pane keeps build on Claude and delegates review to agy during fallback
- **WHEN** fallback is active, a Build pane runs on `anthropic`, `agy-review-senior-engineer.md` is discoverable, and `agy` Gemini quota is available
- **THEN** a `subagent` call to `mid-engineer` stays unmodified on Pi/Claude, and a `subagent` call to `review-senior-engineer` is rewritten to `lotan-agy-review-senior-engineer` with a `LOTAN_AGY_TASK_V2:` base64url task

#### Scenario: Non-delegable subagent stays on Pi/Claude during fallback
- **WHEN** fallback is active on a latched `google-ai-ultra` pane and a `subagent` call targets `build-orchestrator`, targets a custom persona with no discoverable `agy-<persona>.md`, or explicitly pins `model`
- **THEN** the call is not rewritten to `lotan-agy-*` and runs on Pi/Claude

### Requirement: Fail-closed `agy` agent discovery across plugin, user, and workspace paths
The Lotan Pi extension SHALL locate `launch.mjs` across `cwd`, `$LOTAN_ASSETS_ROOT`, `$LOTAN_REPO`, and `~/.lotan`. It SHALL register `lotan-agy-<persona>` only when `agy-<persona>.md` is readable in `~/.gemini/config/plugins/lotan/agents/`, `~/.gemini/config/agents/`, or a `<cwd>/.agents/agents.json` directory whose realpath (and file realpath) stays strictly inside `realpath(cwd)`.

#### Scenario: Consumer worktree delegates via user-scope Gemini plugin agents and `lotan tiers resolve`
- **WHEN** a latched `google-ai-ultra` Build pane runs in a consumer worktree without `.lotan/`, `~/.gemini/config/plugins/lotan/agents/agy-ux-designer.md` and `~/.lotan/scripts/antigravity_delegate/launch.mjs` exist, and `agy` Gemini quota is available
- **THEN** `lotan-agy-ux-designer` is registered, `subagent` calls to `ux-designer` route to `lotan-agy-ux-designer`, and `launch.mjs` resolves model and effort via `lotan tiers resolve --agy ux-designer --json`

#### Scenario: Symlinked workspace `.lotan/agy-agents` escaping worktree fails closed to Pi/Claude
- **WHEN** fallback is active, `~/.gemini/config/plugins/lotan/agents/` and `~/.gemini/config/agents/` lack `agy-mid-engineer.md`, and `<cwd>/.agents/agents.json` points to a symlinked `.lotan/agy-agents` whose realpath lies outside `realpath(cwd)`
- **THEN** the Lotan Pi extension does not register `lotan-agy-mid-engineer` and `subagent` calls to `mid-engineer` remain on Pi/Claude

### Requirement: Full canonical and overlay persona delegation parity
The delegable persona set SHALL include all 4 canonical review personas, all 12 canonical non-orchestrator build personas (adding `architecture-documenter`, `ux-designer`, and `video-producer`), and `add`-mode overlay `author` and `review` personas from `~/.lotan/overlay/overlay.toml` and (unless `LOTAN_STEALTH=1`) `<cwd>/.agents/overlay/overlay.toml`, excluding `build-orchestrator` and `lotan-research`.

#### Scenario: Repo overlay persona is delegated in normal mode and ignored in stealth mode
- **WHEN** `<cwd>/.agents/overlay/overlay.toml` declares an `add`-mode author persona `infra-devops-engineer` with a non-escaping `<cwd>/.agents/agy-agents/agy-infra-devops-engineer.md`
- **THEN** `lotan-agy-infra-devops-engineer` is registered when `LOTAN_STEALTH` is unset, and is neither read nor registered when `LOTAN_STEALTH=1`

### Requirement: Blocking single-call `lotan-agy-*` invocations use `tasks` array for `pi-subagents` 0.91
When rewriting a blocking (`async: false`) single-call `subagent` invocation targeting `lotan-agy-<persona>`, the Lotan Pi extension SHALL emit `{ async: false, tasks: [{ agent, task }] }` with top-level `agent` and `task` removed and SHALL NOT emit `workflow` or `args`. If the serialized input exceeds `16 KiB`, the call SHALL remain unmodified on Pi/Claude.

#### Scenario: Blocking build delegation rewrites to single-element `tasks` array
- **WHEN** a latched `google-ai-ultra` pane invokes `subagent({ agent: "mid-engineer", task: "implement fix", async: false })` while `lotan-agy-mid-engineer` is registered and `agy` Gemini quota is available
- **THEN** the call is rewritten to `{ async: false, tasks: [{ agent: "lotan-agy-mid-engineer", task: "LOTAN_AGY_TASK_V2:<base64url>" }] }` with no `workflow`, `args`, top-level `agent`, or top-level `task` keys

#### Scenario: Oversized blocking task stays on Pi/Claude
- **WHEN** a blocking single-call `subagent` invocation's `LOTAN_AGY_TASK_V2:` payload pushes the rewritten `tasks` input above `16 KiB`
- **THEN** the extension leaves the call unmodified on Pi/Claude

### Requirement: Lotan offers user-only `lotan-session-handoff` both outside and inside repository installs

`skill-discovery.ts` SHALL include `lotan-session-handoff` in `LIFECYCLE_SKILLS` and `USER_ONLY_SKILLS`, offering its valid `~/.lotan/pi-resources/skills/lotan-session-handoff/SKILL.md` wrapper passively both outside **and** inside Lotan repository installs. It SHALL suppress the offer only when `<ancestor>/.agents/skills/lotan-session-handoff/SKILL.md` or `~/.agents/skills/lotan-session-handoff/SKILL.md` already exists.

#### Scenario: Non-repository Pi session discovers `lotan-session-handoff` alongside lifecycle wrappers

- **WHEN** a Pi session starts outside a Lotan repository install with a valid user-scope install
- **THEN** `resources_discover` includes `~/.lotan/pi-resources/skills/lotan-session-handoff/SKILL.md` passively alongside `lotan-skill-author`, `lotan-persona-author`, and `lotan-context-author`

#### Scenario: Repository Pi session still discovers user-only `lotan-session-handoff` without duplicating repo skills

- **WHEN** a Pi session starts inside a Lotan repository carrying `.lotan/adapters/adapter.toml` and no `.agents/skills/lotan-session-handoff/SKILL.md`
- **THEN** `resources_discover` suppresses the 16 repo-installed lifecycle wrappers and offers only `~/.lotan/pi-resources/skills/lotan-session-handoff/SKILL.md`

#### Scenario: Explicit repo or user `.agents/skills/` copy shadows `lotan-session-handoff`

- **WHEN** either `<repo>/.agents/skills/lotan-session-handoff/SKILL.md` or `~/.agents/skills/lotan-session-handoff/SKILL.md` exists
- **THEN** `skill-discovery.ts` suppresses `~/.lotan/pi-resources/skills/lotan-session-handoff/SKILL.md` so Pi sees no duplicate skill
