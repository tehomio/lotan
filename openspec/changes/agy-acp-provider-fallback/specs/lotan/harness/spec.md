# lotan/harness Specification Delta

## ADDED Requirements

### Requirement: Telemetry-independent google-ai-ultra 429 detection
The Lotan Pi extension SHALL register a telemetry-independent `message_end` listener that inspects assistant error responses on `google-ai-ultra`. On an HTTP 429 matching monthly/quota exhaustion it SHALL immediately latch `~/.lotan/agy-fallback.json` (`source: "auto"`, `reason: "quota-exhausted"`, `expiresAtMs` at `00:00 UTC` on the 1st of the next calendar month); on generic HTTP 429s it SHALL record timestamps within a 5-minute window and latch (`reason: "consecutive-429"`) on the second consecutive 429. A non-error `google-ai-ultra` assistant message while inactive SHALL clear the recent 429 window. All file operations SHALL be bounded, private (`0600` in `0700` `~/.lotan`), and never-fatal.

#### Scenario: Pi session detects monthly quota exhaustion 429 without telemetry configured
- **WHEN** telemetry is disabled and a Pi session receives a `google-ai-ultra` `message_end` with `stopReason: "error"` and `errorMessage` containing `429` and `monthly quota exceeded`
- **THEN** the extension atomically writes `~/.lotan/agy-fallback.json` with `active: true`, `source: "auto"`, and `reason: "quota-exhausted"` without throwing

### Requirement: Fallback subagent delegation via antigravity_delegate
When `.lotan/scripts/antigravity_delegate/launch.mjs` and `.lotan/agy-agents/agy-<persona>.md` are present, the Lotan Pi extension SHALL register `lotan-agy-<persona>` runtime agents backed by `pi-subagents` `external-cli` (`launch.mjs` invoking `agy --agent agy-<persona> ... --output-format json`) for delegable build and review personas. While fallback is active (either `agy_fallback: true` on the pane's journaled spawn or an active `~/.lotan/agy-fallback.json`), `subagent` tool calls SHALL resolve the pane's logical provider from the run journal first and route as follows:
- `anthropic` Build pane: build subagents stay on Pi/Claude; review subagents route to `lotan-agy-<persona>` (with `LOTAN_AGY_TASK_V2:<base64url>` task encoding) when `agy` Gemini quota is available, falling back to same-family `shachar-review-anthropic-<persona>` if unavailable.
- Latched `google-ai-ultra` Build pane: delegable build subagents route to `lotan-agy-<persona>` (with `LOTAN_AGY_TASK_V2:<base64url>` encoding) when `agy` Gemini quota is available; review subagents route to native Pi Claude (`shachar-review-anthropic-<persona>`).
- Non-delegable subagents (including `build-orchestrator`, personas without `agy-<persona>.md`, calls with ineligible overrides such as `model`/`thinking`/`fast`/`outputSchema`/`context: "fork"`/`skill`, calls using `action`/`workflowScript`/`options.script`, calls with unresolved placeholders, or calls whose `LOTAN_AGY_TASK_V2:` encoded payload exceeds `16 KiB`) SHALL remain on Pi/Claude.
- Blocking (`async: false`) single-call targets eligible for `lotan-agy-<persona>` SHALL be rewritten into a one-task `workflow: "parallel"` call (satisfying `pi-subagents`' `external-cli` constraint) when the resulting workflow args fit within `16 KiB`, else SHALL remain on Pi/Claude.

#### Scenario: Latched google-ai-ultra Build pane delegates build subagent to agy and reviews on Claude
- **WHEN** a Build pane was spawned with `provider: "google-ai-ultra"` and `agy_fallback: true` (Claude orchestrator) and `agy` Gemini quota is available
- **THEN** a `subagent` call to `mid-engineer` is rewritten to `lotan-agy-mid-engineer` with a `LOTAN_AGY_TASK_V2:` base64url task, and a `subagent` call to `review-senior-engineer` is rewritten to `shachar-review-anthropic-review-senior-engineer`

#### Scenario: Anthropic Build pane keeps build on Claude and delegates review to agy during fallback
- **WHEN** fallback is active, a Build pane runs on `anthropic`, and `agy` Gemini quota is available
- **THEN** a `subagent` call to `mid-engineer` stays unmodified on Pi/Claude, and a `subagent` call to `review-senior-engineer` is rewritten to `lotan-agy-review-senior-engineer` with a `LOTAN_AGY_TASK_V2:` base64url task

#### Scenario: Non-delegable subagent stays on Pi/Claude during fallback
- **WHEN** fallback is active on a latched `google-ai-ultra` pane and a `subagent` call targets a custom persona with no `agy-<persona>.md` or explicitly pins `model`
- **THEN** the call is not rewritten to `lotan-agy-*` and runs on Pi/Claude

## MODIFIED Requirements

### Requirement: Interactive Lotan usage status
Lotan SHALL show usage from `~/.lotan/usage.json` (accepting N provider rotations with `rotations.length >= 1` plus optional `antigravity` Gemini buckets) in any interactive Pi session, including outside a workspace and without telemetry. It SHALL match the live public session selection uniquely, highlight `G:` as `*G:` when the active model provider is `google-ai-ultra`, and when `google-ai-ultra` fallback is active SHALL label the Gemini segment `G(agy):` (highlighted `*G(agy):` when the pane's logical provider is `google-ai-ultra`). It SHALL use only private files under `~/.lotan` without provider calls, auth reads, or Lotan subprocesses. When `~/.lotan` or `usage.json` does not exist (`ENOENT`), Lotan SHALL clear its status entry and render no usage text.

#### Scenario: Statusline shows G(agy) indicator during fallback
- **WHEN** `google-ai-ultra` fallback is active on a latched `google-ai-ultra` Build pane and `~/.lotan/usage.json` contains fresh `antigravity` Gemini buckets
- **THEN** the Lotan statusline renders `*G(agy):` for the Gemini quota segment
