# Proposal: Automatic `agy` Fallback for `google-ai-ultra` Monthly Quota Exhaustion

## Problem

After `multi-provider-model-flipping`, Lotan runs Google Gemini panes natively in Pi via the `google-ai-ultra` provider (`gemini-4-neon`, `gemini-4-hydrogen`, etc.) while observing Gemini quota from `agy usage --json`. In practice, Pi's native `google-ai-ultra` OAuth/ACP surface can exhaust its monthly quota independently of Antigravity CLI (`agy`) quota, returning HTTP 429 (`RESOURCE_EXHAUSTED` / monthly quota exceeded) while `agy` itself still has healthy `gemini-5h` and `gemini-weekly` headroom.

Today, when native `google-ai-ultra` hits monthly quota exhaustion:
- Running `google-ai-ultra` Build and Research panes fail repeatedly on HTTP 429 until manually intervened.
- The scheduler keeps admitting new panes onto native `google-ai-ultra` because `agy usage --json` still reports low `gemini-5h`/`gemini-weekly` usage.
- Cross-family review routing in `.lotan/harness/lotan/src/reviewer-routing.ts` still targets native Pi `shachar-review-google-ai-ultra-*` agents, which also hit 429.
- The existing `.lotan/scripts/antigravity_delegate/` bridge (`launch.mjs` + `resolve.py`) and `.lotan/agy-agents/agy-*.md` definitions already exist in the tree, but are no longer wired into the Lotan Pi extension.

Lotan needs a transparent, persisted fallback mode on `google-ai-ultra` that auto-latches on monthly quota exhaustion or repeated 429s, immediately recycles running native `google-ai-ultra` Build panes onto a Claude orchestrator with `agy` subagent delegation, preserves cross-family build/review separation, and auto-clears at `00:00 UTC` on the 1st of the next calendar month (with manual CLI override).

## Scope

### In scope
- Persist a user-wide fallback latch at `~/.lotan/agy-fallback.json` (`0600` inside `0700` `~/.lotan`), shared by the Go conductor/scheduler/CLI and the Lotan Pi extension.
- Add telemetry-independent HTTP 429 detection for `google-ai-ultra` in the Lotan Pi extension (plus belt-and-braces worker-exit classification in the scheduler) with immediate latching on monthly/quota exhaustion and 2-consecutive-429s-within-5-minutes latching, auto-clearing at `00:00 UTC` on the 1st of the next calendar month.
- Add `[usage] agy_fallback` (`"auto"` default, `"off"`, `"force"`) in `internal/config` and `lotan fallback [status|on|off|clear]` CLI subcommand plus `lotan status` visibility.
- In the conductor and scheduler, keep `google-ai-ultra` transparently in `[usage] auth_keys`: pause fallback admission when `anthropic` hits 95% halt, pin Research panes to `anthropic` during fallback, immediately recycle running native `google-ai-ultra` Build panes onto Claude orchestrator + `agy` fallback via the existing handoff/revive mechanism, and launch latched `google-ai-ultra` Build panes with `anthropic` orchestrator model/effort and `agy_fallback: true` journaled on `run.spawned`/`run.revived`.
- Restore `antigravity_delegate` (`external-cli` → `launch.mjs` → `agy --agent agy-<persona> ... --output-format json`) runtime agent registration in `.lotan/harness/lotan/src/reviewer-routing.ts`, implementing the Build/Review subagent swap during fallback and a compact `G(agy):` indicator in `render-usage.ts`.

### Out of scope
- Introducing a new provider key in `[usage] auth_keys` (the retired `antigravity-gemini` key remains refused).
- Mid-session hot-swapping of a running Pi orchestrator's model without recycling the pane.
- Replacing or rewriting `.lotan/scripts/antigravity_delegate/launch.mjs` or `resolve.py` (restored and reused as-is).
- Adding a direct HTTP/OAuth monthly quota probe for `google-ai-ultra`.
- Dashboard (`lotan/dashboard`) or Hub UI (`lotan/web`) panel changes.

## Settled decisions

1. **Delegation backend**: Restore and use the existing `antigravity_delegate` bridge (`pi-subagents` `external-cli` → `agy --agent agy-<persona> -p ... --output-format json`).
2. **Trigger & recovery**: Auto-latch immediately on `google-ai-ultra` HTTP 429 matching monthly/quota exhaustion, or after 2 consecutive `google-ai-ultra` 429s within 5 minutes; auto-clear at `00:00 UTC` on the 1st of the next calendar month; support manual CLI toggle/clear persisted across restarts.
3. **Config & provider model**: Transparent fallback mode on `google-ai-ultra` (keep `auth_keys = ["anthropic", "google-ai-ultra"]`); enabled by default when `google-ai-ultra` is in `auth_keys` and `agy` is available, with `[usage]` config to disable or force.
4. **Mid-run transition**: Immediately recycle running native `google-ai-ultra` Build panes onto Claude orchestrator + `agy` fallback via the existing handoff/revive mechanism when the latch activates.
5. **Research panes & Anthropic halt**: Pin Research panes to `anthropic` during fallback, and pause fallback admission whenever `anthropic` hits 95% halt (since the orchestrator requires Claude).
6. **Subagent routing during fallback**: Claude is always the orchestrator; Build panes swap build/review subagents between Claude and `agy` (`anthropic` pane → Claude build / `agy` review; latched `google-ai-ultra` pane → `agy` build / Claude review; non-delegable subagents stay on Pi/Claude).

## Affected Public Surfaces

- `lotan/configuration` — `[usage] agy_fallback` (`"auto"` | `"off"` | `"force"`, default `"auto"`).
- `lotan/throttling` — `~/.lotan/agy-fallback.json` latch lifecycle (429 auto-latch, `00:00 UTC` 1st-of-month auto-clear, manual override), Anthropic 95% halt coupling during fallback, and immediate recycling of native `google-ai-ultra` Build panes on latch activation.
- `lotan/worker` — Build pane Claude orchestrator launch for latched `google-ai-ultra` panes (`provider: "google-ai-ultra"`, `agy_fallback: true`, orchestrator model/effort from `anthropic`), and Research pane pinning to `anthropic` during fallback.
- `lotan/journal` — `_scheduler` events `usage.agy_fallback_activated` and `usage.agy_fallback_cleared`, and additive `agy_fallback` boolean on `run.spawned` / `run.revived`.
- `lotan/cli` — `lotan fallback [status|on|off|clear] [--note TEXT] [--json]` subcommand and `agy_fallback` reporting in `lotan status` (text and JSON).
- `lotan/harness` — Telemetry-independent `google-ai-ultra` 429 detection, `lotan-agy-<persona>` external-cli subagent delegation via `antigravity_delegate/launch.mjs` during fallback, and `G(agy):` statusline indicator.
