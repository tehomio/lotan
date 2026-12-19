# Multi-Surface UX Persona & Skill Suite and Hub Web UI Revamp (`0.14.0`)

## Problem

Lotan's embedded Hub Web UI (`internal/hubui/web/`) has grown organically to cover multi-repo fleet status, shared hub drains and leases, managed supervisor streams, live terminals, benchmarks, and bearer tokens, but its UX suffers from structural usability, visual hierarchy, accessibility, and completeness issues:

1. **Unscalable navigation and flat visual hierarchy.** `App.tsx` renders every registered client as a flat top-level link in a wrapping bar, `Overview.tsx` stacks three distinct abstraction levels into one flat page, and `Supervisors.tsx` stacks seven full-width cards vertically without layout prioritization or streaming chat ergonomics.
2. **Broken states, missing confirmations, and accessibility gaps.** Dangerous deploy badges reference an undefined `.badge.err` class; initial auth probe flashes blank `null`; `Ago` timestamps never tick; destructive actions mix native `window.confirm()` dialogs with unconfirmed Kill/Revoke buttons; `Questions.tsx` omits `ApprovalView.findings` inline; `ParetoChart` labels collide; and the 155-line dark-only stylesheet lacks light mode, responsive breakpoints, focus rings, and ARIA landmarks/live regions.
3. **Already-implemented Hub API capabilities are unreachable from the UI.** `lotan-server` already exposes Sign out (`DELETE /api/v1/auth/session`), Forget stale client (`DELETE /api/v1/clients/{id}`), Delete stale supervisor (`DELETE /api/v1/supervisors/{id}`), Allow `no-auto` shared drain (`POST /api/v1/repos/{repoId}/drains/{beadId}/allow`), and standalone client controls (`clear-exhausted`, `drain-add`, `kill-pane`), none of which are surfaced in the browser.
4. **No dedicated UX persona, evidence-grounded skill suite, or required UI verification gate.** Lotan has no `ux-designer` persona, no multi-surface UX skill suite grounded in published industry guidance (Google, Meta, Netflix, Apple, W3C, Nielsen Norman Group), no `[ux]` lifecycle configuration to route UI paths (`package_owners`) across web and native desktop repositories, and no required `ux-verify` gate in `/build` formulas.

## Scope

### In scope
- **Phase 1 — Multi-surface UX persona, skill suite, lifecycle config, and Build verification gate:**
  - Add core persona `ux-designer` (`role = "author"`, tier `capable`) registered in `.lotan/adapters/{adapter,tiers,agy-tiers}.toml` with rendered Pi and Agy adapters.
  - Add multi-surface skill suite: advertised router `lotan-ux`, hidden sub-skills (`lotan-ux-research`, `lotan-ux-design`, `lotan-ux-implement`, `lotan-ux-audit`), and advertised/callable `lotan-ux-verify`, backed by curated 1-hop industry evidence reference leaves covering Web UIs and native desktop apps (including Rust native GUIs), plus offline skill tests/evals.
  - Extend `.lotan/schemas/lifecycle.schema.yaml`, `internal/lifecycleconfig/`, and `lotan status` / `lotan verify` with a layered `[ux]` policy table (`surface`, `paths`, `guidance`, `preview_command`, `preview_url`, `verify_command`, `screenshot_dir`) that automatically binds `[ux].paths` to `ux-designer` in `package_owners`.
  - Add a required `ux-verify` step to `.beads/formulas/lotan-build-direct.formula.toml` and `.beads/formulas/lotan-build.formula.toml` (fast no-op when no `[ux].paths` files changed; fail-closed on missing Playwright/verification harness or blocking violations).
- **Phase 2 — Hub Web UI revamp (executed by `ux-designer` using the Phase 1 suite) targeting `0.14.0`:**
  - Migrate `internal/hubui/web/` to Tailwind CSS v4 + Radix/Base UI accessible primitives + Lucide icons.
  - Deliver a high-density operational console with Dark + Light themes, collapsible persistent sidebar + repo switcher, `Cmd/Ctrl+K` command palette & keyboard shortcuts, responsive desktop + mobile layouts, 2-column Supervisor workstation with auto-scrolling markdown/code chat (`Cmd/Ctrl+Enter`), live-ticking relative timestamps, accessible confirmation modals replacing `window.confirm()`, inline research approval findings, fixed dangerous-action badges, and interactive accessible Pareto chart.
  - Wire the seven already-implemented Hub HTTP endpoints missing from the UI with zero proto/backend breaking changes.
  - Ship a deterministic `@playwright/test` + `@axe-core/playwright` verification suite (`mise run hubui:verify`) wired into GitHub Actions CI (`web-and-harness`) and activate `[ux]` (`surface = "web"`, `paths = ["internal/hubui/"]`, `verify_command = "mise run hubui:verify"`) in `tehomio/lotan`'s `.agents/lifecycle.toml` at the tail of the epic once the host `lotan` binary is rebuilt from the epic branch.
  - Update `docs/scheduler-web.md`, `docs/scheduler-lifecycle-selection.md`, `AGENTS.md`, and `openspec/specs/lotan/README.md`.

### Out of scope
- Protobuf (`proto/lotan/hub/v1/*.proto`) or Go Hub backend (`internal/hubserver/`) breaking or additive API changes; Phase 2 operates exclusively over existing Hub HTTP/SSE/WS endpoints.
- Adding a separate read-only `ux-reviewer` persona seat.
- Adding a new Go `ux` domain to `internal/researchstd/sources.toml` (UX industry evidence lives in skill reference leaves).
- Configuring `[ux]` inside external repositories (such as `baal-client`); they adopt via their own `.agents/lifecycle.toml` using the core multi-surface capability.
- Writing prose-matching or static config-inventory tests prohibited by `docs/testing.md`.

## Settled decisions

1. **Persona topology & ownership:** Single core `ux-designer` persona (`role = "author"`, tier `capable`) owns UI/UX end-to-end (research/IA, design tokens/specs, UI implementation, and visual/accessibility verification). No separate `ux-reviewer` seat.
2. **Multi-surface scope (Web + Native Desktop):** `ux-designer`, the `lotan-ux` skill suite, and the `[ux]` lifecycle table MUST be multi-surface rather than web-only, supporting both Web UIs (such as Lotan's Hub Web UI) and native desktop applications (such as Rust native apps like `baal-client`), separating platform-agnostic UX principles from surface-specific implementation and verification guidance.
3. **Skill suite shape & evidence base:** One advertised router skill (`lotan-ux`) linking hidden modular sub-skills (`disable-model-invocation: true`: research/heuristics, design/IA/tokens, implementation, and audit), plus a dedicated advertised/callable verification skill (`lotan-ux-verify`). Curated 1-hop reference leaves under `.lotan/skills/lotan-ux/references/` ground the suite in published industry evidence and guidelines (Google Material Design 3, HEART & Web Vitals/RAIL; Meta React/UI ergonomics & design systems; Netflix Hawkins & streaming-ops UI; Apple HIG & native desktop ergonomics; W3C WCAG 2.2 AA, WAI-ARIA APG & AccessKit/OS accessibility trees; Nielsen Norman Group usability heuristics; high-density operational console patterns). Industry UX sources live in skill reference leaves rather than adding a new Go domain to `internal/researchstd/sources.toml`.
4. **Surface-aware `[ux]` lifecycle config & required `ux-verify` gate:** Extend `internal/lifecycleconfig/` and `.lotan/schemas/lifecycle.schema.yaml` with a layered `[ux]` table (`surface`: `"web"` | `"native"` | `"tui"` | `"hybrid"`, `paths`, `guidance`, `preview_command`, `preview_url`, `verify_command`, `screenshot_dir`), surfacing in `lotan status` / `lotan status --json` and binding `paths` prefix ownership in `package_owners` to `ux-designer` (with `.agents/lifecycle.toml` configuring `surface = "web"` and `paths = ["internal/hubui/"]` in `tehomio/lotan`). Add a required `ux-verify` step to `lotan-build.formula.toml` and `lotan-build-direct.formula.toml` (fast no-op when no `[ux].paths` files changed):
   - When `surface = "web"` (or `"hybrid"` with web surface): Playwright verification via `lotan-ux-verify` (Playwright MCP and/or `verify_command`) is **required** (non-optional) and blocks the step if Playwright is unavailable or finds blocking violations.
   - When `surface = "native"` (or `"tui"`): a repo-configured `verify_command` (e.g., headless GUI/snapshot/AccessKit/screenshot harness) is **required**, plus visual screenshot inspection of emitted artifacts by `ux-designer`, blocking if `verify_command` is unconfigured or fails.
5. **Hub Web UI revamp scope (for `0.14.0`):** Full UX/IA overhaul over existing Hub HTTP/SSE/WS APIs with zero proto/backend breaking changes, plus wiring already-built Hub server routes currently missing from the UI (Sign out `DELETE /api/v1/auth/session`, Forget stale client, Allow `no-auto` drain, Clear exhausted, Add drain / Kill pane on standalone clients, Delete stale supervisor).
6. **Hub Web UI stack, aesthetic & CI Playwright suite:** Migrate `internal/hubui/web/` to Tailwind CSS v4 + Radix/Base UI accessible headless primitives + Lucide icons, implementing a high-density operational console (Linear / Vercel / Datadog-inspired) with Dark + Light theme toggle (dark-first, `prefers-color-scheme` + persisted preference), collapsible persistent sidebar + repo switcher, responsive layouts, `Cmd/Ctrl+K` command palette & keyboard shortcuts, 2-column Supervisor workstation (sticky controls/approvals/status + auto-scrolling markdown/code chat with `Cmd/Ctrl+Enter`), live-ticking relative timestamps, accessible modals replacing `window.confirm()`, inline research approval findings, fixed dangerous-action badges, and interactive accessible Pareto chart. Ship a deterministic `@playwright/test` + `@axe-core/playwright` suite (`mise run hubui:verify`) runnable locally and in CI with mocked Hub SSE/API fixtures covering desktop + mobile viewports, dark + light themes, WCAG 2.2 AA accessibility, and zero console/page errors.
7. **Single phased epic & dogfooding:** Deliver as one phased epic targeting `0.14.0`: Phase 1 implements and validates the `ux-designer` persona, `lotan-ux` + `lotan-ux-verify` skill suite, `[ux]` lifecycle config & `package_owners` routing, and Build formula `ux-verify` gate; Phase 2 executes the Hub Web UI revamp packages assigned to `persona:ux-designer` using those new skills and Playwright verification gate.

## Target Release

`0.14.0` (landed as a single phased epic on `epic/<id>` targeting `main`, released via `release-please`).

## Affected Specifications and Documentation

- **Specs:**
  - `lotan/configuration` — `[ux]` lifecycle table schema, defaults, layering, validation, and `package_owners` binding to `ux-designer`.
  - `lotan/cli` — `lotan status` (text + `--json`) exposing `lifecycle.ux` and `ux-designer` owner, and `lotan verify` reporting `[ux]` validation failures.
  - `lotan/web` — revamped Hub Web UI capabilities, unwired-endpoint bindings, theme/navigation/accessibility invariants, and `mise run hubui:verify` Playwright + axe-core verification gate.
- **Personas, skills & formulas:** `.lotan/personas/ux-designer.md`, `.lotan/adapters/{adapter,tiers,agy-tiers}.toml`, `.lotan/skills/lotan-ux*.md`, `.lotan/skills/lotan-ux{,-verify}/references/**`, `.beads/formulas/lotan-build{,-direct}.formula.toml`, `.lotan/workflows/lotan-build.md`, rendered `.agents/` and `.lotan/agy-agents/`.
- **Web UI & CI:** `internal/hubui/web/**`, `.config/mise/conf.d/go.toml`, `.github/workflows/ci.yml`, `.agents/lifecycle.toml`, `.gitignore`.
- **Docs:** `docs/scheduler-web.md`, `docs/scheduler-lifecycle-selection.md`, `AGENTS.md`, `openspec/specs/lotan/README.md`.
