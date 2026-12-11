# Tasks: Multi-Provider Model Flipping with Native Pi `google-ai-ultra`

Dependency-ordered, file-disjoint packages. Owners are assigned to the lowest capable engineer tier per `.shachar/adapters/lifecycle.toml`.

## 1. `usage-n-provider` (`mid-engineer`, depends on: none)
- **Files:** `internal/events/vocabulary.go`, `internal/usage/rotation.go`, `internal/usage/provider.go`, `internal/usage/snapshot.go`, `internal/usage/*_test.go`
- [ ] 1.1 Add `ProviderGoogleAIUltra = "google-ai-ultra"` in `internal/events` and `internal/usage`.
- [ ] 1.2 Generalize `Rotations`, `Snapshot.Rotations`, and `Sampler` from fixed `[2]` arrays to provider-keyed slices/maps while preserving the v1 `usage.json` wire format (`version`, `publishedAtMs`, `freshForMs`, `rotations`, optional `antigravity`).
- [ ] 1.3 Add behavioral tests for N-provider rotation sampling and v1 snapshot round-trip compatibility (`go test ./internal/usage/...`).

## 2. `tiers-and-config` (`mid-engineer`, depends on: `usage-n-provider`)
- **Files:** `.shachar/adapters/tiers.toml`, `internal/config/types.go`, `internal/config/load.go`, `internal/config/usage.go`, `internal/config/tiers.go`, `cmd/shachar/config_cmd.go`, `internal/config/*_test.go`
- [ ] 2.1 Add `[tiers.<tier>.google-ai-ultra]` defaults to `.shachar/adapters/tiers.toml` (`frontier`: `gemini-4-neon`/`xhigh`, `capable`: `gemini-4-neon`/`high`, `balanced`: `gemini-4-neon`/`medium`, `efficient`: `gemini-4-hydrogen`/`low`).
- [ ] 2.2 Refuse `"antigravity-gemini"` in `[usage] auth_keys` with a `KindConfig` migration error naming `google-ai-ultra`, and remove the `antigravity-gemini` → `anthropic` special-case rewrite in `validateTierRefs`.
- [ ] 2.3 Add `[worker] research_persona` (default `"architect"`), validate as a persona name, surface it in `shachar config`, and allow `{model}`/`{effort}` in `[worker] research_command`.
- [ ] 2.4 Add behavioral tests for migration refusal, `research_persona` validation, and tier binding resolution (`go test ./internal/tiers/... ./internal/config/...`).

## 3. `activation-n-provider` (`mid-engineer`, depends on: `tiers-and-config`)
- **Files:** `internal/activation/render.go`, `internal/activation/*_test.go`
- [ ] 3.1 Emit structured per-provider reviewer bindings in `.pi/settings.json` for all bound providers in the tier ladder.
- [ ] 3.2 Emit strict `modelScope.agents["shachar-review-<provider>-<persona>"]` allowlists (including `anthropic-account-2..10` mirrors for `anthropic`) so native Pi runtime reviewer agents pass strict model scoping.
- [ ] 3.3 Add behavioral tests covering multi-provider activation with `google-ai-ultra` (`go test ./internal/activation/...`).

## 4. `conductor-and-wiring` (`mid-engineer`, depends on: `usage-n-provider`, `tiers-and-config`)
- **Files:** `cmd/shachar/usage_wiring.go`, `internal/conductor/throttle.go`, `internal/conductor/*_test.go`, `cmd/shachar/*_test.go`
- [ ] 4.1 Wire `events.ProviderGoogleAIUltra` to `agyFleetProvider` in `cmd/shachar/usage_wiring.go` (replacing `ProviderAntigravityGemini`).
- [ ] 4.2 Remove `pauseOnAnthropicHalt` from `internal/conductor/throttle.go` so Anthropic halts never pause `google-ai-ultra`.
- [ ] 4.3 Include scheduler-dispatched Research panes in per-provider `retireProviderTargets` for 95% forced handoffs.
- [ ] 4.4 Add behavioral tests verifying Anthropic halt isolation and Research pane forced handoff (`go test ./internal/conductor/... ./cmd/shachar/...`).

## 5. `scheduler-n-provider-and-research` (`senior-engineer`, depends on: `tiers-and-config`, `conductor-and-wiring`)
- **Files:** `internal/scheduler/paneprovider.go`, `internal/scheduler/panemodel.go`, `internal/scheduler/spawnpane.go`, `internal/scheduler/revive.go`, `internal/scheduler/*_test.go`
- [ ] 5.1 Update `choosePaneProvider` and `apiPaneProvider` to break ties and fall back in `[usage] auth_keys` order (removing hardcoded `anthropic` bias) and remove `orchestratorSettingsProvider`.
- [ ] 5.2 Generalize `crossFamily` to return `true` iff any other discovered provider in `orders.Providers` is not halted.
- [ ] 5.3 Extend headroom provider selection, `{model}`/`{effort}` substitution (from `[worker] research_persona`, without Build's `orchestratorFloor`), `provider` journaling on `run.spawned`/`run.revived`, and per-provider cap counting to scheduler-dispatched Research panes.
- [ ] 5.4 Add 3-provider tie-breaking, N-provider `crossFamily`, and Research pane flipping/journaling tests (`go test ./internal/scheduler/...`).

## 6. `lotan-extension-routing` (`senior-engineer`, depends on: `usage-n-provider`, `activation-n-provider`)
- **Files:** `.shachar/harness/lotan/src/snapshot.ts`, `.shachar/harness/lotan/src/reviewer-routing.ts`, `.shachar/harness/lotan/src/render-usage.ts`, `.shachar/harness/lotan/test/*.test.ts`
- [ ] 6.1 Relax `decodeSnapshot` to accept `rotations.length >= 1` with any valid provider label and export `providerHeadroom(snapshot, provider)` covering rotation providers and `google-ai-ultra` (`antigravity` `gemini-5h`/`gemini-weekly`).
- [ ] 6.2 Retire `shachar-agy-*` external-CLI registration, `launch.mjs` checks, `SHACHAR_AGY_TASK_V2:` encoding, and blocking-single `workflow: "parallel"` in `reviewer-routing.ts`.
- [ ] 6.3 Register native Pi runtime agents `shachar-review-<provider>-<persona>` from `.pi/settings.json` reviewer bindings and route `REVIEW_SET` `subagent` calls to the available non-self provider with lowest `usedPercent`, falling back to same-family only when all other providers are unavailable/halted.
- [ ] 6.4 Highlight `*G:` in `render-usage.ts` when `ctx.model?.provider === 'google-ai-ultra'`, add unit tests in `.shachar/harness/lotan/test/`, and verify `mise run harness-telemetry:test` and `mise run go:generate`.

## 7. `adapters-and-docs` (`junior-engineer`, depends on: `tiers-and-config`, `activation-n-provider`, `scheduler-n-provider-and-research`, `lotan-extension-routing`)
- **Files:** `docs/scheduler*.md`, generated harness adapters (`mise run go:adapters:render`)
- [ ] 7.1 Update scheduler docs for native `google-ai-ultra`, N-provider flipping, `[worker] research_persona`, and dynamic reviewer routing, removing stale `.pi/settings.same-family.json` prose.
- [ ] 7.2 Re-render harness adapters (`mise run go:adapters:render`) and verify `mise run go:adapters:check`, `mise run go:test`, and `mise run go:lint` pass.
