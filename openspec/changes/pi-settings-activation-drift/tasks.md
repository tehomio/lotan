# Tasks: Pi Settings Auto-Activation, Drift Verification, and Unroutable Provider Handling

## Checklist

- [ ] 1.1 **T1** (`mid-engineer`): Add `ResolveProfile`, `Check`/`CheckStealth`, and `Sync` to `internal/activation`
- [ ] 1.2 **T2** (`mid-engineer`, depends on T1): Auto-re-activate `.pi/settings.json` in repo-scope `shachar init`
- [ ] 1.3 **T3** (`mid-engineer`, depends on T1): Detect `.pi/settings.json` drift and unroutable `auth_keys` in `shachar verify`
- [ ] 1.4 **T4** (`senior-engineer`): Scheduler unroutable-provider diagnostic, cap-respecting Pass 2, and routability-checked `crossFamily`
- [ ] 1.5 **T5** (`technical-writer`, depends on T2, T3, T4): Update scheduler and CLI documentation

---

## Task Details

### T1: Add `ResolveProfile`, `Check`, and `Sync` to `internal/activation`
- **Owner:** `mid-engineer`
- **Files:** `internal/activation/check.go`, `internal/activation/activate.go`, `internal/activation/check_test.go`
- **Scope:**
  - Implement `ResolveProfile(root string)` matching `.pi/persona-profiles/*.json` against existing `.pi/settings.json`'s `defaultProvider`, sole profile, or ladder default provider (returning an ambiguity error if multiple match).
  - Implement read-only `Check(root string, authKeys []string)` (and stealth variant `CheckStealth(roots, authKeys)`) comparing `.pi/settings.json` against `Render` output and verifying every `authKeys` provider has a `p/`-prefixed route for `build-orchestrator` plus `reviewerBindings` when multiple providers are bound.
  - Implement idempotent `Sync(root string)` that renders and atomically writes `.pi/settings.json` only when changed (skipping when no profile exists).
  - Add focused behavioral tests in `internal/activation/check_test.go`.

### T2: Auto-re-activate `.pi/settings.json` in repo-scope `shachar init`
- **Owner:** `mid-engineer`
- **Depends on:** T1
- **Files:** `cmd/shachar/init_cmd.go`, `cmd/shachar/init_cmd_test.go`
- **Scope:**
  - Call `activation.Check` / `activation.Sync` in repo-scope `runInitSubcommand` (skipped for `--user`; `--stealth` already runs `ActivateStealth`).
  - Ensure drifted `.pi/settings.json` bypasses the payload no-op shortcut (`initEmitNoOp`), appears in the interactive confirmation plan, and is written under `--yes` or confirmed prompt.
  - Report activation result in `initDocument` (`activation` JSON field) and text output when `.pi/settings.json` is written.
  - Add behavioral tests for `shachar init --yes` auto-activating on fresh/updated tiers and on settings-only drift.

### T3: Detect `.pi/settings.json` drift and unroutable `auth_keys` in `shachar verify`
- **Owner:** `mid-engineer`
- **Depends on:** T1
- **Files:** `cmd/shachar/verify_cmd.go`, `cmd/shachar/verify_cmd_test.go`
- **Scope:**
  - In `runVerifySubcommand` (repo scope and stealth mode, when harness is Pi and overlay is not refused), run `activation.Check` / `activation.CheckStealth`.
  - Append a `verifyFinding{Check: "pi-settings", Detail: ...}` naming the drift or missing `auth_keys` provider(s) and exact remediation command (`shachar activate <profile>` or `shachar init --yes`), causing `shachar verify` to exit `1`.
  - Add behavioral tests verifying exit `1` on stale/missing-provider `.pi/settings.json` and exit `0` after activation.

### T4: Scheduler unroutable-provider diagnostic, cap-respecting Pass 2, and accurate `crossFamily`
- **Owner:** `senior-engineer`
- **Files:** `internal/scheduler/paneprovider.go`, `internal/scheduler/panemodel.go`, `internal/scheduler/spawn.go`, `internal/scheduler/revive.go`, `internal/scheduler/paneprovider_test.go`, `internal/scheduler/panemodel_test.go`, `internal/scheduler/spawnpane_provider_test.go`, `internal/scheduler/revive_provider_test.go`
- **Scope:**
  - Update `choosePaneProvider` to report discovered, un-halted providers skipped because `!routable(p)` and to NOT fall through to Pass 2 (ignoring throttle caps) when a routable provider is at/above cap while an unroutable sibling still has spare cap.
  - Journal a clear non-fatal drift diagnostic on `_scheduler` when configured, discovered providers are unroutable in `.pi/settings.json` (naming the provider(s), settings path, and `shachar activate` remediation).
  - When cap is exhausted on routable providers while an unroutable sibling has spare cap, defer/refuse the spawn cleanly (releasing the claim without parking the bead) with the drift diagnostic.
  - Update `crossFamily` to require that at least one other discovered, un-halted provider is actually routable (and has reviewer bindings in Pi settings) before journaling `cross_family: true`.
  - Update existing test fixtures (`paneProviderSettings` in `panemodel_test.go`, `researchUltraSettings` in `spawnpane_provider_test.go`, and `TestPaneProviderNoCodexTableStaysAnthropic`) to align with the new `cross_family` routability/`reviewerBindings` contract, and add behavioral tests for all three behaviors.

### T5: Update scheduler and CLI documentation
- **Owner:** `technical-writer`
- **Depends on:** T2, T3, T4
- **Files:** `docs/scheduler.md`, `docs/scheduler-configuration-zellij-2.md`, `docs/scheduler-usage-throttle.md`
- **Scope:**
  - Document repo-scope `shachar init` auto-activation of `.pi/settings.json`, `shachar verify`'s `pi-settings` drift check, and the scheduler's unroutable-provider cap/diagnostic and `cross_family` behavior.
