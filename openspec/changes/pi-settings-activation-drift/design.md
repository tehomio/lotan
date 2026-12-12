# Design: Pi Settings Auto-Activation, Drift Verification, and Unroutable Provider Handling

## Overview

This change closes the activation-drift gap between `.shachar/adapters/tiers.toml` and `.pi/settings.json` across three layers:

1. **Proactive sync (`internal/activation` + `cmd/shachar/init_cmd.go`)**: Repo-scope `shachar init` resolves the active persona profile and re-activates `.pi/settings.json` whenever it differs from `activation.Render`, keeping `.pi/settings.json` in lockstep with `.shachar/adapters/tiers.toml` just as `--stealth` already does.
2. **Read-only drift gate (`internal/activation` + `cmd/shachar/verify_cmd.go`)**: `shachar verify` runs a read-only check comparing `.pi/settings.json` against `activation.Render` and verifying that every configured `[usage] auth_keys` provider is routable, reporting a `verifyFinding` (exit `1`) with remediation instructions on drift.
3. **Runtime safety & visibility (`internal/scheduler/`)**: When a discovered, un-halted `[usage] auth_keys` provider is unroutable in `.pi/settings.json`, the scheduler emits an explicit drift diagnostic on `_scheduler`, refuses to let Pass 2 exceed another provider's throttle cap to compensate for the unroutable sibling, and requires routability in `crossFamily()`.

## Architecture & Interfaces

### 1. Profile Resolution & Drift Check (`internal/activation/`)

Add two pure/read-only helpers in `internal/activation/` (new file `internal/activation/check.go` or in `activate.go`):

- **`ResolveProfile(root string) (name string, profileBytes []byte, ok bool, err error)`**:
  - Reads `.pi/persona-profiles/*.json` in `root`.
  - If `.pi/persona-profiles/` does not exist or has no `.json` files, returns `("", nil, false, nil)` (no profile to auto-activate).
  - If `.pi/settings.json` exists and parses with a non-empty `defaultProvider`, matches the profile whose `defaultProvider` equals it (if exactly one matches).
  - Else if there is exactly one `.json` profile in `.pi/persona-profiles/`, selects it.
  - Else if a profile matches `ladder.DefaultProvider()`, selects it.
  - If multiple profiles match ambiguously, returns an explicit error naming the candidate profiles so `init`/`verify` can instruct the operator to run `shachar activate <profile>`.
- **`Check(root string, authKeys []string) (DriftReport, error)`**:
  - Read-only; writes nothing.
  - Loads `tiers.Load(root)`, `.shachar/adapters/adapter.toml`, existing `.pi/settings.json`, and resolves the profile via `ResolveProfile(root)` (if no profile exists and `.pi/settings.json` exists, synthesizes profile via `Render` with `Profile: nil` only in stealth; in repo mode without `.pi/settings.json` and without profiles, reports `Skipped: true`).
  - Runs `Render(Inputs{...})` and compares the rendered bytes against the on-disk `.pi/settings.json` (`bytes.Equal`).
  - Checks that for every provider `p` in `authKeys`, `adapters.PersonaModelFor(onDisk, p, "build-orchestrator")` returns a `p/`-prefixed route (and `subagents.reviewerBindings` is present when `len(ladder.Providers()) > 1`).
  - Returns `DriftReport{Profile, Drifted, MissingProviders, MissingReviewerBindings, Remediation}` where `Remediation` is `shachar activate <profile>` (or `shachar init --yes`).
- **`Sync(root string) (SyncResult, error)`**:
  - Uses `ResolveProfile(root)` + `Render(...)`.
  - If no profile exists in `.pi/persona-profiles/`, returns `SyncResult{Skipped: true}` (non-Pi or unprofiled repos are untouched).
  - If `.pi/settings.json` is already byte-identical to `Render`, returns `SyncResult{Profile, Changed: false}`.
  - Otherwise atomically writes `.pi/settings.json` via `writeAtomic` and returns `SyncResult{Profile, Changed: true, Settings: path}`.

### 2. Repo-Scope `shachar init` (`cmd/shachar/init_cmd.go`)

- In `runInitSubcommand` (repo scope only; `--user` skips it, `--stealth` already calls `activation.ActivateStealth`):
  - Before the no-op early return (`initEmitNoOp`), check whether `.pi/settings.json` needs sync (via `activation.Check` or dry-run). If payload assets all match **and** `.pi/settings.json` is drifted, do **not** take the no-op path: include `.pi/settings.json` in the confirmation plan (when not `--yes`) and run `activation.Sync(target.Root)` to write it!
  - After `update.InstallRecorded` succeeds (when `rep.OK()`), run `activation.Sync(target.Root)` so newly installed/updated `.shachar/adapters/tiers.toml` immediately refreshes `.pi/settings.json`.
  - Surface activation status in `initDocument` (additive optional field `Activation *initActivation` in JSON and a concise `activated: .pi/settings.json (profile <name>)` line in text output when changed; no-op when already up to date).

### 3. `shachar verify` Drift & Routability Gate (`cmd/shachar/verify_cmd.go`)

- In `runVerifySubcommand`, when `target.Scope == install.ScopeRepo` (and `!overlayRefused` and `cfgErr == nil` and harness is Pi):
  - Call `activation.Check(target.Root, cfg.Usage.AuthKeys)`.
  - If `.pi/settings.json` is drifted, missing any configured `auth_keys` provider, or missing `reviewerBindings`, append a `verifyFinding{Check: "pi-settings", Detail: "..."}` explaining what is stale/missing and naming the exact remediation command (`shachar activate <profile>` or `shachar init --yes`).
  - Because `newVerifyPayload` already sets `OK: report.Clean() && !tc.refused && len(findings) == 0`, any finding causes `shachar verify` to print `refused [pi-settings]: ...` and exit `exitDrift` (`1`).
  - Stealth mode (`stealth == true`): verify `<RenderedRoot>/.pi/settings.json` against `Render` with `Profile: nil` using the same finding mechanism.

### 4. Scheduler Unroutable-Provider Handling & `crossFamily` (`internal/scheduler/`)

- **Cap-respecting `choosePaneProvider` (`internal/scheduler/paneprovider.go`)**:
  - Pass 1 remains: among `orders.Providers` that are `Discovered && !Halted && routable(p) && live[p] < p.Cap`, pick the lowest `Pct` (ties in `auth_keys` order).
  - Track whether any discovered, un-halted provider with `live[p] < p.Cap` was skipped solely because `!routable(p)`.
  - **Pass 2 rule**: Only fall back to ignoring `p.Cap` if NO discovered, un-halted provider with remaining cap was skipped for being unroutable — OR return `""` (no eligible provider under cap) when a healthy provider is at/above cap while a sibling with spare cap is unroutable, so the scheduler does **not** blow past Anthropic's `cap = 1` to compensate for a stale `.pi/settings.json`.
  - Specifically, let `choosePaneProvider` return `(provider string, skippedUnroutable []string, capExhausted bool)`:
    - When `provider == ""` and `capExhausted` is true (all routable providers are at/above their throttle cap while an unroutable sibling had remaining cap), `chooseProvider` returns a clear non-fatal deferral / `ErrProviderCapExhausted` (or refuses the spawn with a `KindConfig`-adjacent or throttle-deferral error that releases the claim without parking the bead, so the tick skips spawning until either capacity frees up or `.pi/settings.json` is fixed).
    - Wait — let's make sure the exact behavior is clean and safe: if `routable` provider is under cap (e.g., 1st pane on Anthropic when `cap = 1`), it still spawns on Anthropic (with the drift diagnostic journaled), AND when Anthropic is already at `cap = 1` (2nd pane), Pass 2 does **not** over-allocate Anthropic! Instead, `buildPaneModel` returns a deferral/refusal naming the unroutable provider and `.pi/settings.json` remediation so the bead is released back to `open` (not parked) and retried once `.pi/settings.json` is updated or Anthropic drops below cap.
- **Drift diagnostic (`internal/scheduler/panemodel.go`, `spawn.go`, `revive.go`)**:
  - Whenever `skippedUnroutable` is non-empty during `chooseProvider`, record a diagnostic note on `_scheduler` (same pattern as `resolvePaneBudget`'s non-fatal scheduler note, deduplicated per tick or per spawn) naming the unroutable provider(s), the settings path, and `shachar activate` remediation.
- **Accurate `crossFamily` (`internal/scheduler/paneprovider.go`, `panemodel.go`)**:
  - Change `crossFamily(orders *ThrottleOrders, provider string, routable func(string) bool) bool` to require `routable(p.Provider)` (when `routable != nil`) in addition to `p.Provider != provider && p.Discovered && !p.Halted`.
  - For Pi settings (`b.ladder == nil`), also check that `subagents.reviewerBindings` exists in `b.raw` (or a routable review binding exists for `p.Provider`) so `cross_family: true` is only journaled when cross-family reviewer routing can actually happen.
  - When a command uses neither `{model}` nor `{effort}` (no `paneBinding` loaded), pass `routable = nil` (preserving existing behavior for unrouted commands).

### 5. Lotan Repository Configuration

- Run `shachar activate claude` in `lotan` (or verify via `shachar init --yes` once implemented) so `lotan`'s `.pi/settings.json` has `google-ai-ultra` and `reviewerBindings`.
- Check whether `lotan` should commit `.agents/scheduler.toml` with `usage.auth_keys = ["anthropic", "google-ai-ultra"]` or keep it local; if `lotan` commits no `.agents/scheduler.toml` by design, document that in the task and only update `.pi/settings.json` / docs as appropriate.

## Failure Modes & Mitigations

| Failure mode | Behavior |
|---|---|
| Repo has no `.pi/persona-profiles/` (non-Pi or unprofiled repo) | `activation.Sync` and `activation.Check` treat it as skipped (no-op); `shachar init` and `shachar verify` stay green. |
| Repo has multiple `.pi/persona-profiles/*.json` and no existing `.pi/settings.json` to disambiguate | `ResolveProfile` returns an ambiguity error; `shachar init` / `shachar verify` instructs the operator to run `shachar activate <profile>`. |
| `.pi/settings.json` has unowned user keys | `activation.Render` preserves all unowned top-level and `subagents` keys (existing contract), so `Sync` never clobbers user settings. |
| Stale `.pi/settings.json` in a running fleet | First pane below cap still runs on the routable provider with an explicit `_scheduler` drift diagnostic and `cross_family: false`; second pane will not exceed the routable provider's throttle cap while the unroutable sibling holds spare cap. |
| `shachar init` with `--yes` when only `.pi/settings.json` is drifted | Does not take the payload no-op shortcut; updates `.pi/settings.json` and reports it. |

## Testing Strategy

Behavior-driven tests through public interfaces only (per `AGENTS.md`):
- `internal/activation`: `ResolveProfile`, `Check` (clean, drifted bytes, missing `auth_keys` provider, missing `reviewerBindings`, no-profile skip, ambiguous profiles), and `Sync` (writes on drift, no-op when clean, preserves unowned keys).
- `cmd/shachar`:
  - `init` tests: repo-scope `shachar init --yes` auto-activates `.pi/settings.json` both on fresh/updated tiers and when payload assets already match but `.pi/settings.json` is drifted; `--user` does not touch `.pi/settings.json`.
  - `verify` tests: `shachar verify` exits `1` with `pi-settings` finding and remediation when `.pi/settings.json` is drifted or missing a configured `auth_keys` provider, and exits `0` once activated.
- `internal/scheduler`:
  - `choosePaneProvider` tests: unroutable discovered provider is reported in `skippedUnroutable`; Pass 2 does NOT exceed a routable provider's cap when an unroutable sibling has remaining cap; Pass 2 still works normally when all discovered providers are routable and at cap.
  - `crossFamily` tests: returns `false` when the only other discovered, un-halted provider is unroutable in `.pi/settings.json`, and `true` once routable.
  - Spawn/revive tests: drift diagnostic is journaled on `_scheduler` when a configured provider is unroutable; `run.spawned` journals `cross_family: false`.
- Full validation: `mise run go:generate`, `mise run go:test`, `mise run go:lint`.
