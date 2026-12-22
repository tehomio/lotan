# lotan/harness Specification Delta

## MODIFIED Requirements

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

## ADDED Requirements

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
