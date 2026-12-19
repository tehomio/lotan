# Design: Multi-Surface UX Persona & Skill Suite and Hub Web UI Revamp (`0.14.0`)

## Context & Grounding

- **Lifecycle config resolver (`internal/lifecycleconfig/`, `.lotan/schemas/lifecycle.schema.yaml`, `internal/cli/lifecycle_report.go`):**
  - `resolve.go:93-105` defines `Effective` serialized directly into `lotan --json status`; `resolve.go:138-193` layers `Core -> Global -> Repo -> HomeLocal -> Label`.
  - `architecture.go:19-189` establishes the exact pattern for optional multi-field lifecycle tables with `Point[T]` source tracking, relative path validation (`architecturePath`), URL validation (`boardURL`), and empty-string clearing (`optional`).
  - `owners.go:10-86` resolves `PackageOwners` from core entries plus `.agents/overlay/overlay.toml`. Non-core `lifecycle.toml` layers cannot declare raw `package_owners` (`resolve.go:324`). Extending `resolveOwners` to accept resolved `UX` appends `Owner{Persona: "ux-designer", EngineerTier: "none", Paths: ux.Paths.Value, Source: ux.Paths.Source}` whenever `ux.Paths.Value` is non-empty, giving every repo automatic path-based routing to the core `ux-designer` persona.
  - `internal/cli/lifecycle_report.go:90-149` prints resolved lifecycle tables in `lotan status`, pinned by `internal/cli/testdata/status-lifecycle.golden`.
- **Persona, skill, and adapter system (`internal/adapters/`, `internal/personastd/`, `internal/personaaudit/`, `internal/skillstd/`, `internal/skilllint/`, `internal/payload/archive/`):**
  - Core personas live in `.lotan/personas/<name>.md` and register in `.lotan/adapters/adapter.toml` (`[descriptions]`, `[roles]`, `[persona.pi.<name>]`), `.lotan/adapters/tiers.toml`, and `.lotan/adapters/agy-tiers.toml`.
  - `internal/personaaudit/boundaries.go:18-41` (`tool-boundary-compliance`) restricts `"review"` personas from `edit`/`write`/mutating tools. Because `ux-designer` owns design, implementation, and visual verification end-to-end, its role MUST be `"author"` with empty `[persona.pi.ux-designer]` (full read/write/edit/bash/MCP toolset, including Playwright MCP and image inspection).
  - `internal/skillstd/standards.toml` enforces canonical XML sections (`<when-to-use>`, `<inputs>`, `<workflow>`, `<outputs>`, `<stop-conditions>`, `<references>`), advertised `description` <= 350 chars (hard 1024) with third-person voice and anti-trigger, pairwise sibling Jaccard < 0.55, body <= 250 lines (hard 500), and 1-hop `resource-reachability` over `references/`, `scripts/`, `assets/`.
  - `internal/researchstd/check.go:53-59` errors on any active source in `internal/researchstd/sources.toml` not cited by `skill`/`persona`/`context` meta-standards. Industry UX evidence therefore lives in curated 1-hop skill reference leaves under `.lotan/skills/lotan-ux/references/` rather than adding a new Go domain to `researchstd`.
  - `internal/payload/archive/archive.go:95` normalizes archived files to mode `0o644` and bundles `.lotan/personas`, `.lotan/skills`, `.lotan/adapters`, `.lotan/schemas`, `.lotan/workflows`, and `.beads/formulas`.
- **Scheduler & Phase 2 `persona:ux-designer` dispatch safety (`internal/scheduler/paneorchestrator.go`, `.lotan/workflows/lotan-build.md`):**
  - Verified against `internal/scheduler/paneorchestrator.go:6,68` and `docs/scheduler-lifecycle-selection.md:145-151`: the scheduler NEVER uses a bead's `persona:<name>` label to bind the Build pane's model/effort; Build panes always launch on `[worker] orchestrator_persona` (`build-orchestrator`). `persona:ux-designer` is a pure data label consumed inside the worktree by `lotan-build` / `lotan-build-direct`.
  - **Subtle Phase 1 -> Phase 2 boundary:** `internal/lifecycleconfig/validate.go:154` refuses unknown top-level keys in `lifecycle.toml`. Therefore:
    1. Keep `[ux]` **omitted** from `.lotan/adapters/lifecycle.toml` (Go `resolveUX` supplies core defaults when absent), preserving backward compatibility with pre-`0.14.0` binaries on repos that do not configure `[ux]`.
    2. In `tehomio/lotan`, Phase 1 `T4` adds `[ux]` to `.agents/lifecycle.toml` on the epic branch once `T1` (`internal/lifecycleconfig/ux.go`) has merged into `epic/<id>`. Phase 2 beads carry `persona:ux-designer` labels directly (and are blocked on `T4`), and `lotan-build` / `lotan-build-direct` inside `tehomio/lotan` worktrees resolve `.agents/agents/ux-designer.md` and `.lotan/agy-agents/agy-ux-designer.md` directly from the worktree checkout. If the host workstation's global `lotan` binary on `PATH` predates `0.14.0`, Phase 2 runs can invoke `go run ./cmd/lotan --json status` (or rebuild/install `lotan` from `epic/<id>`) to read `lifecycle.ux`.
- **Hub Web UI & Hub server (`internal/hubui/`, `internal/hubserver/`, `proto/lotan/hub/v1/`):**
  - `internal/hubui/web/build.sh` runs `npm ci --ignore-scripts --no-audit --no-fund && npm run --silent build` during `mise run go:generate`. Playwright browser binaries MUST NOT be downloaded inside `npm ci` or `build.sh`; `mise run hubui:verify` installs/uses Chromium explicitly.
  - All seven missing UI actions already exist in `internal/hubserver/http.go:236-272`, `api.go:399-470`, `dispatch_api.go:349-415`, and `auth.go:521-528` (exact contracts in Section 5.3).

---

## 1. Architecture Overview

```text
Phase 1: Core Multi-Surface UX Capability (ships in payload.tar.gz for all repos)
  .lotan/personas/ux-designer.md (role=author, tier=capable)
        │
        ├──► lotan-ux (advertised router, 1-hop industry refs)
        │      ├──► lotan-ux-research  (hidden: discovery, heuristics, flows)
        │      ├──► lotan-ux-design    (hidden: IA, tokens, states, specs)
        │      ├──► lotan-ux-implement (hidden: web & native UI engineering)
        │      └──► lotan-ux-audit     (hidden: heuristic, a11y & visual audit)
        │
        └──► lotan-ux-verify (advertised/callable verification skill)
               ├── surface = "web"|"hybrid" ──► REQUIRED Playwright MCP and/or verify_command
               └── surface = "native"|"tui" ──► REQUIRED verify_command + screenshot inspection
        │
  internal/lifecycleconfig/ux.go ([ux] table -> package_owners["ux-designer"])
        │
  lotan-build[-direct].formula.toml (fast no-op -> REQUIRED ux-verify gate)

Phase 2: Dogfooding on tehomio/lotan (all UI packages owned by persona:ux-designer)
  internal/hubui/web/ (React 19 + Tailwind CSS v4 + Radix/Base UI + Lucide + xterm.js)
        ├── Persistent collapsible sidebar + repo switcher + Cmd/Ctrl+K palette
        ├── Dark/Light theme toggle + design tokens + responsive layouts
        ├── 2-column Supervisor workstation + inline findings + accessible Pareto chart
        ├── All 7 unwired Hub HTTP routes wired with accessible ConfirmDialog modals
        └── Deterministic @playwright/test + @axe-core/playwright (`mise run hubui:verify`)
```

---

## 2. Core Persona: `ux-designer`

### 2.1 Persona Specification (`.lotan/personas/ux-designer.md`)
- **Structure (`internal/personastd/standards.toml`):** Canonical XML sections `<role>`, `<boundaries>`, `<workflow>`, `<output-contract>`, `<escalation>`, body <= 110 lines, zero prose tier claims (`prose-tier-redundant`), zero hardcoded model IDs (`model-specific-hack`), zero template duplication.
- **Role & authority:**
  - Single core seat owning UI/UX end-to-end across **Web UIs** and **Native Desktop / TUI applications** (including Rust native GUIs such as `egui`, `iced`, `GPUI`, `Tauri`, `GTK`/`Cocoa`/`WinUI` bindings): user flows & information architecture, design tokens & component architecture, frontend/UI implementation, and visual/accessibility verification.
  - Reads `[ux]` policy (`surface`, `paths`, `guidance`, `preview_command`, `preview_url`, `verify_command`, `screenshot_dir`) from `lotan --json status | jq .lifecycle.ux` rather than hardcoding repo frameworks or paths.
  - Invokes the `lotan-ux` skill suite and `lotan-ux-verify` (phrased as `"invokes the lotan-ux skill suite"` — never `"delegates to \`lotan-ux\`"`, avoiding `escalation-target-valid` false hits in `internal/personaaudit/escalation.go:15`).
  - **Strict boundaries:** Only edits UI/UX files within `[ux].paths` (or the assigned UI work package) plus co-located UI tests, verification harnesses, and UI docs. Never modifies backend business logic, protobuf contracts, scheduler/hub server code, or unrelated infrastructure; escalates missing API contracts or backend defects to `architect` or `pane`, and missing verification toolchains (unavailable Playwright / missing native display harness) to `human` rather than skipping verification.
- **Manifest registrations:**
  - `.lotan/adapters/adapter.toml`:
    - `[descriptions]` entry <= 380 chars with explicit exclusion cue (`"Never modifies backend services, protobuf schemas, scheduler internals, or unrelated docs."`) and pairwise Jaccard < 0.50 against all 15 sibling personas.
    - `[roles]` `ux-designer = "author"`.
    - Empty `[persona.pi.ux-designer]` table (full toolset: read, write, edit, bash, Playwright MCP, image inspection).
  - `.lotan/adapters/tiers.toml`: `[personas.ux-designer]` with `tier = "capable"` (inherits `capable` `high` effort across providers for visual/design reasoning and implementation).
  - `.lotan/adapters/agy-tiers.toml`: `[personas.ux-designer.gemini]` (`model = "gemini-4-neon-high"`, `effort = "high"`) and `[personas.ux-designer.claude]` (`model = "claude-opus-5-5-high"`, `effort = "high"`).

---

## 3. Multi-Surface Skill Suite (`lotan-ux*`) & Evidence Catalog

### 3.1 Skill Topology (2 Advertised + 4 Hidden Sub-Skills)

Every skill uses canonical XML sections (`<when-to-use>`, `<inputs>`, `<workflow>`, `<outputs>`, `<stop-conditions>`, `<references>`), body <= 250 lines, and relative links strictly inside `.lotan/skills/` so repo and user-home installs resolve identically.

| Skill | Visibility | Responsibility | 1-Hop Reference Links |
|---|---|---|---|
| `lotan-ux` | Advertised (`description` <= 350 chars, third-person, anti-trigger `"Not for backend APIs, infrastructure, or prose docs"`, Jaccard < 0.55) | Multi-surface UX router: reads `lifecycle.ux.surface` (or detects from repo), classifies intent (`research`, `design`, `implement`, `audit`, `verify`), and dispatches to the matching sibling. | `./lotan-ux-{research,design,implement,audit}.md`, `./lotan-ux-verify.md`, `./lotan-ux/references/{industry-principles,accessibility-and-ergonomics,surface-web,surface-native-desktop}.md` |
| `lotan-ux-research` | `disable-model-invocation: true` | User-task analysis, Nielsen heuristic evaluation, job-to-be-done flow mapping, friction inventory, and measurable success metrics (Google HEART / task completion) across web or native apps. | `./lotan-ux.md`, `./lotan-ux/references/industry-principles.md`, `./lotan-ux/references/accessibility-and-ergonomics.md` |
| `lotan-ux-design` | `disable-model-invocation: true` | Information architecture, navigation hierarchy, semantic design token systems (color/surface/contrast, type scale, spacing, elevation, motion), explicit state matrices (loading/empty/error/offline/stale/destructive), and surface-appropriate component specs. | `./lotan-ux.md`, `./lotan-ux/references/{industry-principles,accessibility-and-ergonomics,surface-web,surface-native-desktop}.md` |
| `lotan-ux-implement` | `disable-model-invocation: true` | Production UI engineering across surfaces: semantic HTML/ARIA/Tailwind/headless primitives for Web; idiomatic widget/layout/DPI/native-shortcut/AccessKit patterns for Native Desktop (including Rust GUIs). Hands off directly to `lotan-ux-verify`. | `./lotan-ux.md`, `./lotan-ux-verify.md`, `./lotan-ux/references/{accessibility-and-ergonomics,surface-web,surface-native-desktop}.md` |
| `lotan-ux-audit` | `disable-model-invocation: true` | Read-only UX/a11y/visual critique against Nielsen heuristics, WCAG 2.2 AA, layout density, keyboard ergonomics, and platform conventions; returns severity-ranked findings without editing files. | `./lotan-ux.md`, `./lotan-ux/references/{industry-principles,accessibility-and-ergonomics,surface-web,surface-native-desktop}.md` |
| `lotan-ux-verify` | Advertised & directly callable (`description` <= 350 chars, third-person, anti-trigger `"Not for authoring designs, writing backend tests, or skipping browser/native UI checks"`) | **Fail-closed UI verification gate** used standalone and by Build `ux-verify`: executes required surface verification (Playwright MCP and/or `verify_command` for `web`/`hybrid`; `verify_command` + screenshot inspection for `native`/`tui`), enforces WCAG 2.2 AA + zero console/page errors + multimodal screenshot inspection across viewports/themes, and blocks if tooling or checks fail. | `./lotan-ux-verify/references/verification-rubric.md`, `./lotan-ux/references/{accessibility-and-ergonomics,surface-web,surface-native-desktop}.md` |

### 3.2 Curated 1-Hop Industry Evidence Reference Leaves

1. **`.lotan/skills/lotan-ux/references/industry-principles.md`** (Platform-agnostic UX foundations):
   - **Google:** Material Design 3 (tonal surface elevation, semantic color roles, adaptive canonical layouts, motion physics), HEART framework (Happiness, Engagement, Adoption, Retention, Task Success), RAIL / Core Web Vitals responsiveness budgets (100ms input feedback, 60fps interaction, zero layout shift).
   - **Meta:** React/UI ergonomics (colocated state, optimistic vs confirmed feedback, resilient loading/error boundaries, composable accessible primitives), Design Systems governance (single source of truth tokens, avoiding ad-hoc one-off styles).
   - **Netflix:** Hawkins Design System principles (high-contrast dark-mode studio/ops ergonomics, progressive disclosure of dense metadata, predictable keyboard focus navigation, zero-jank live data updates).
   - **Apple HIG:** Clarity, deference, depth; platform-native affordances, safe destructive confirmation patterns (explicit verb labels, never generic "OK"), predictable shortcut conventions, respectful motion (`prefers-reduced-motion`).
   - **Nielsen Norman Group:** 10 Usability Heuristics (visibility of system status, match between system and real world, user control & freedom, consistency & standards, error prevention, recognition rather than recall, flexibility/accelerators, minimalist aesthetic, error recovery, contextual help).
   - **Operational Console Patterns (Linear / Vercel / Datadog):** High information density with scannable tabular numerals (`tabular-nums`), persistent workspace navigation + quick switcher (`Cmd/Ctrl+K`), monotonic semantic status badges (icon + label + color, never color alone), live-stream ergonomics without scroll hijacking.
2. **`.lotan/skills/lotan-ux/references/accessibility-and-ergonomics.md`**:
   - **W3C WCAG 2.2 Level AA:** 4.5:1 normal text contrast, 3:1 large text & UI component/focus-ring contrast, non-color status encoding, 24x24px minimum target size (WCAG 2.2 SC 2.5.8), visible focus indicators (SC 2.4.11/2.4.13), reflow at 320px/mobile without horizontal page scroll.
   - **WAI-ARIA Authoring Practices Guide (APG):** Dialog focus trap & Escape restore, Tabs (`tablist`/`tab`/`tabpanel` arrow keys), Combobox/Command palette (`aria-activedescendant`), Live regions (`aria-live="polite"` vs `role="alert"`), semantic landmarks (`<nav>`, `<main>`, skip link).
   - **Native Accessibility Trees:** AccessKit (Rust), macOS NSAccessibility, Windows UI Automation, Linux AT-SPI — role/label/state exposure, keyboard tab order, screen-reader announcements, high-contrast/system font scaling.
3. **`.lotan/skills/lotan-ux/references/surface-web.md`**:
   - CSS architecture (semantic custom properties, Tailwind CSS v4 `@theme` tokens, dark/light `color-scheme` + `prefers-color-scheme` + `localStorage` without FOUC), accessible headless primitives (Radix / Base UI) over native `window.confirm()`, live-stream SSE/WebSocket UX (reconnection banners, scroll-lock detection, relative timestamp ticking), responsive breakpoints, and Playwright + `@axe-core/playwright` verification patterns.
4. **`.lotan/skills/lotan-ux/references/surface-native-desktop.md`**:
   - Native desktop & Rust GUI patterns (`egui`, `iced`, `GPUI`, `Tauri`, GTK/Cocoa/WinUI): HiDPI/fractional scaling, native window chrome & menu bars, OS-standard shortcuts (`Cmd` vs `Ctrl`), keyboard-first navigation, non-blocking async/background I/O so the UI thread never stalls (>16ms frame budget), AccessKit wiring, and headless verification harnesses (golden screenshot capture, AccessKit tree assertions, headless software-renderer / `xvfb-run` / `wgpu` software adapter tests).
5. **`.lotan/skills/lotan-ux-verify/references/verification-rubric.md`**:
   - Surface dispatch matrix (`web`, `native`, `tui`, `hybrid`), mandatory failure gates (Playwright unavailable or failing on `web`/`hybrid`; `verify_command` missing or failing on `native`/`tui`/`hybrid`), multimodal screenshot inspection checklist (overflow/clipping, contrast/readability in dark & light themes, alignment/spacing, overlapping SVG/chart labels, broken badges/icons, mobile reflow), and structured pass/fail output format.

### 3.3 Offline Skill Tests & Evals
- `.lotan/skills/lotan-ux/evals/evals.json` (`schema_version: 1`) + `evals/graders/*.py` + `tests/test_ux_router.py`: `trigger`, `anti-trigger`, and `loaded` routing cases covering both Web (`surface = "web"`) and Native Rust Desktop (`surface = "native"`) requests and verifying delegation to all hidden siblings and `lotan-ux-verify`.
- `.lotan/skills/lotan-ux-verify/evals/evals.json` (`schema_version: 1`) + `evals/graders/*.py` + `tests/test_ux_verify.py`: `trigger`, `anti-trigger`, and `loaded` cases testing fail-closed refusal when Playwright is unavailable on `surface = "web"`, fail-closed refusal when `verify_command` is missing on `surface = "native"`, and passing verification on mocked web & native fixtures.

---

## 4. Surface-Aware `[ux]` Lifecycle Configuration & Build `ux-verify` Gate

### 4.1 TOML & JSON Schema (`.lotan/schemas/lifecycle.schema.yaml`)

```toml
# Example: tehomio/lotan (.agents/lifecycle.toml)
[ux]
surface = "web"
paths = ["internal/hubui/"]
guidance = "Embedded React + Tailwind CSS v4 + Radix/Base UI + Lucide operational console for lotan-server. Support dark and light themes, desktop and mobile viewports, WCAG 2.2 AA, and all existing Hub HTTP/SSE/WS endpoints without proto changes."
preview_command = "npm --prefix internal/hubui/web run preview -- --host 127.0.0.1 --port 4173"
preview_url = "http://127.0.0.1:4173"
verify_command = "mise run hubui:verify"
screenshot_dir = "internal/hubui/web/test-results/screenshots"
```

```toml
# Example: Rust native desktop app such as baal-client (.agents/lifecycle.toml)
[ux]
surface = "native"
paths = ["crates/baal-ui/", "src/ui/"]
guidance = "Native Rust desktop application; adhere to native shortcut conventions, HiDPI scaling, AccessKit tree labels, and 60fps UI thread responsiveness."
verify_command = "cargo test --test ui_verify"
screenshot_dir = "target/ux-screenshots"
```

### 4.2 Go Types & Validation (`internal/lifecycleconfig/ux.go`)

```go
// UX is the resolved [ux] multi-surface UI/UX ownership and verification policy.
// Commands are data only: this package never executes them.
type UX struct {
	Surface        Point[*string]  `json:"surface,omitempty"`
	Paths          Point[[]string] `json:"paths"`
	Guidance       Point[*string]  `json:"guidance,omitempty"`
	PreviewCommand Point[*string]  `json:"preview_command,omitempty"`
	PreviewURL     Point[*string]  `json:"preview_url,omitempty"`
	VerifyCommand  Point[*string]  `json:"verify_command,omitempty"`
	ScreenshotDir  Point[*string]  `json:"screenshot_dir,omitempty"`
}
```

- Add `UX UX` (`json:"ux"`) to `Effective` in `internal/lifecycleconfig/resolve.go`.
- **Defaults (when `[ux]` is omitted from core and all layers):** `Surface = nil`, `Paths = []string{}` (non-nil empty slice so JSON renders `[]`, never `null`), all optional strings `nil`, every `Source = Core`.
- **Layering:** `Core -> Global -> Repo -> HomeLocal`, field-by-field overwrite keeping per-field `Source`. An empty string `""` clears lower-layer optional strings; an empty array `[]` clears lower-layer `paths` (keeping clearing layer's `Source`).
- **Field validation (naming `ux.<key>` on refusal):**
  - `ux.surface`: enum `"web" | "native" | "tui" | "hybrid"` (validated when non-empty; empty string clears lower layer).
  - `ux.paths`: array of strings; every entry must satisfy `validPrefix` (relative, non-blank, no leading `/`, no `\`, no `..`, no drive letter `C:`, printable only).
  - `ux.guidance`: `guidanceText` (multiline string, no control chars other than `\n`/`\t`).
  - `ux.preview_command`, `ux.verify_command`: `singleLine` (no control chars).
  - `ux.preview_url`: when non-empty, absolute `http://` or `https://` URL with non-empty `Hostname()`, no `User`, no control chars.
  - `ux.screenshot_dir`: when non-empty, same relative path rules as `architecturePath` (no leading `/`, `\`, `..` segment, or control chars).
- **Cross-field validation on effective `UX`:**
  - `len(ux.Paths.Value) > 0 && ux.Surface.Value == nil` → refuse naming `ux.surface`.
  - `len(ux.Paths.Value) > 0 && (*ux.Surface.Value == "native" || *ux.Surface.Value == "tui" || *ux.Surface.Value == "hybrid") && ux.VerifyCommand.Value == nil` → refuse naming `ux.verify_command`.
- **`package_owners` automatic binding (`internal/lifecycleconfig/owners.go`):**
  - Update `resolveOwners(root string, core []any, ux UX)` to check after resolving core and overlay owners: when `len(ux.Paths.Value) > 0`, if `"ux-designer"` is already registered in `owners` (e.g., via `.agents/overlay/overlay.toml`), return an error naming the duplicate `"ux-designer"` owner; otherwise append `Owner{Persona: "ux-designer", EngineerTier: "none", Paths: slices.Clone(ux.Paths.Value), Source: ux.Paths.Source}`.
- **CLI rendering (`internal/cli/lifecycle_report.go`):**
  - Emit `ux [<source>]: <json>` after `architecture`, with `uxSource(e.UX)` selecting the highest `layerRank` among all 7 `UX` fields (`Core` when none declared). Update `internal/cli/testdata/status-lifecycle.golden`.

### 4.3 Required `ux-verify` Step in Build Formulas

- **Fast no-op scope check (both lanes):** Read `lotan --json status | jq .lifecycle.ux` (or `go run ./cmd/lotan --json status | jq .lifecycle.ux` inside `tehomio/lotan` worktrees if host binary predates `0.14.0`) and `git diff --name-only origin/${LOTAN_PR_BASE_BRANCH:-main}...HEAD`.
  - If `ux.paths.value` is empty OR zero changed files match any prefix in `ux.paths.value`: record `ux_verified=skipped (no ux paths touched)` and close immediately with zero subagent spawn.
- **Required verification when any `[ux].paths` file changed:**
  - Spawn `ux-designer` with `lotan-ux-verify` in `{{run_worktree}}`:
    - `surface == "web"`: **REQUIRED** Playwright verification (run `ux.verify_command.value` when configured AND/OR inspect live `preview_command`/`preview_url` with Playwright MCP), plus multimodal screenshot inspection of `ux.screenshot_dir.value` (dark/light themes, desktop/mobile viewports, WCAG 2.2 AA, zero console/page errors). **Fail-closed:** if Playwright is unavailable or any blocking defect remains, do NOT pass the step — fix defects in the worktree (bounded repair loop) or fail/escalate to `human` if tooling is missing.
    - `surface == "native"` or `"tui"`: **REQUIRED** execution of `ux.verify_command.value` (already required by config validation when `paths` is non-empty) plus multimodal visual inspection of emitted screenshot artifacts in `ux.screenshot_dir.value`. **Fail-closed:** block if `verify_command` is absent, exits non-zero, or visual review finds blocking defects.
    - `surface == "hybrid"`: **REQUIRED** both `ux.verify_command.value` AND Playwright web verification plus multimodal screenshot inspection.
- **Exact formula placement:**
  - `.beads/formulas/lotan-build-direct.formula.toml`: insert step `ux-verify` (`phase = "implement"`, `needs = ["implement"]`, `Persona: ux-designer`) and update `arch-docs` to `needs = ["ux-verify"]` (so any UX fixes land before `arch-docs` and `review-verify`, and `ux-verify` runs on the final UI code before review).
  - `.beads/formulas/lotan-build.formula.toml`: insert step `ux-verify` (`phase = "implement"`, `needs = ["packages-barrier"]`, `Persona: ux-designer`) and update `docs-archive` to `needs = ["ux-verify"]` (verifying the composed multi-package UI bundle before docs/archive and `review-gate`).
  - `.lotan/workflows/lotan-build.md`: document the `ux-verify` fail-closed rule under `## Cross-step SDLC rules`.

---

## 5. Hub Web UI Revamp Architecture (`internal/hubui/web/`)

### 5.1 Frontend Stack & Build/Verify Separation
- **Runtime dependencies (`internal/hubui/web/package.json`):**
  - Keep: `react`, `react-dom`, `@xterm/xterm`, `@xterm/addon-fit`.
  - Add:
    - `tailwindcss` (`v4`) + `@tailwindcss/vite` (CSS-first `@theme` design tokens, zero PostCSS boilerplate, fast Vite 8 builds).
    - Headless accessible UI primitives: `@radix-ui/react-dialog` (accessible modals + command palette + mobile drawer), `@radix-ui/react-dropdown-menu` (overflow/repo/theme actions), `@radix-ui/react-tooltip` (accessible keyboard/hover tooltips), `@radix-ui/react-tabs` (WAI-ARIA APG tabs where appropriate; route-backed tabs keep semantic `<nav>` + `aria-current="page"`).
    - Icons: `lucide-react` (tree-shaken crisp 16px operational icons).
- **Dev/Verification dependencies:**
  - Keep: `typescript`, `vite`, `vitest`, `jsdom`, `@testing-library/react`, `@testing-library/dom`.
  - Add: `@playwright/test`, `@axe-core/playwright`.
- **Critical `go:generate` isolation:**
  - `internal/hubui/web/build.sh` stays `npm ci --ignore-scripts --no-audit --no-fund && npm run --silent build` — **never downloads Chromium** during `go generate ./...`, `mise run go:test`, `mise run go:lint`, or release builds.
  - New mise task `mise run hubui:verify` in `.config/mise/conf.d/go.toml`: ensures dependencies (`npm ci --ignore-scripts --no-audit --no-fund`), ensures Chromium (`npx playwright install chromium` when not already cached), builds the bundle (`npm run build`), and executes `npx playwright test` (which launches `vite preview --host 127.0.0.1 --port 4173` via Playwright `webServer` and intercepts `/api/v1/*` with deterministic fixtures).
  - CI integration in `.github/workflows/ci.yml` (`web-and-harness` job): cache `~/.cache/ms-playwright`, install Chromium + Linux deps (`npx playwright install --with-deps chromium`), run `mise run hubui:verify`, and upload `internal/hubui/web/test-results/` on failure as a workflow artifact.
  - `.gitignore`: ignore `internal/hubui/web/test-results/` and `internal/hubui/web/playwright-report/`.

### 5.2 Design System, Theme Tokens & Information Architecture
- **Aesthetic direction:** High-density operational console (Linear / Vercel / Datadog-inspired): crisp 1px borders, layered tonal surfaces (`--surface-canvas`, `--surface-panel`, `--surface-elevated`, `--surface-hover`), disciplined spacing scale (`4px` grid), `tabular-nums` for counts/tokens/latencies/percentages, monospace for bead IDs, branches, SHAs, and paths.
- **Dark + Light Theme System (`src/theme.ts`):**
  - Mode: `"dark" | "light" | "system"` (default dark-first when no OS preference or `"system"` matching `prefers-color-scheme`; explicit toggle persists in `localStorage["lotan.hubui.theme"]`).
  - Inline `<script>` in `index.html` applies `data-theme="dark"|"light"` and `color-scheme` before first paint (zero FOUC).
  - WCAG 2.2 AA verified contrast tokens in **both** themes (text >= 4.5:1, muted text >= 4.5:1, borders/icons/badges >= 3:1, distinct `:focus-visible` 2px ring token).
  - `TerminalView.tsx` subscribes to active theme and updates xterm.js `options.theme` live when toggled!
- **Persistent Workspace Shell (`src/components/AppShell.tsx`):**
  - Skip-to-content link (`<a href="#main-content">`).
  - **Left Sidebar (collapsible on desktop, slide-over Radix Dialog drawer on `< 1024px`):**
    - Brand header (`lotan hub` + hub version) + live SSE connection status pill (`aria-live="polite"`).
    - Primary nav links with icons & live count badges: `Overview`, `Supervisors` (pending questions + approvals badge), `Terminals`, `Tokens`.
    - **Repositories section:** searchable filter input + scrollable repo list (live/stale indicator dot + attention/question count badge, friendly `repoLabel`, full `repoKey` tooltip). Scales cleanly to 20+ repos with zero nav wrapping.
    - Sidebar footer: Theme toggle (Dark/Light), Command Palette trigger (`⌘K` / `Ctrl+K`), and **Sign out** button.
  - **Command Palette (`src/components/CommandPalette.tsx`):** Global `Cmd/Ctrl+K` (and `/` when not typing in an input) opens a Radix Dialog fuzzy switcher over all routes, registered repositories (and their 5 tabs), supervisors, and theme toggle.
  - **Accessible Confirmation Modal (`src/components/ConfirmDialog.tsx`):** Radix AlertDialog/Dialog primitive with explicit destructive verb button, optional reason input (for endpoints accepting `reason`/`note`, max 256 bytes), keyboard Escape/focus-restore, and busy/error state. Replaces every `window.confirm()` and guards every destructive button.
  - **Initial Auth Probe Loading State:** Replace `App.tsx:105` `return null` with a minimal accessible skeleton/connecting view so initial load never flashes blank.
  - **Live-Ticking Relative Timestamps (`ui.tsx` `Ago`):** Shared 15-second interval store (`useNow()`) so every `<Ago iso={...} />` ticks smoothly without spawning per-timestamp timers.

### 5.3 Complete API Contract for Newly Wired Hub Server Endpoints (Zero Backend/Proto Changes)

All routes live in `internal/hubserver/http.go` behind the existing admin session cookie:

| Feature | HTTP Method & Route | Request JSON (protojson) | Response | UI Placement & Guard |
|---|---|---|---|---|
| Sign out | `DELETE /api/v1/auth/session` | none | `204 No Content` | Sidebar footer; re-probes `/api/v1/hub` (returns to `AuthGate` on `401`, shows subtle "hub auth disabled" notice if hub responds `200`). |
| Forget stale client | `DELETE /api/v1/clients/{clientId}` | none | `204` (`409 client-live`) | Stale client cards on `Overview` & stale banner on `RepoPage`; `ConfirmDialog` required. |
| Delete stale supervisor | `DELETE /api/v1/supervisors/{supervisorId}` | none | `204` | Stale/offline supervisor cards on `/supervisors` & header on `/supervisors/:id`; `ConfirmDialog` required. |
| Allow `no-auto` shared drain | `POST /api/v1/repos/{repoId}/drains/{beadId}/allow` | `{"note?": string <= 256B}` | `200 HubDrainEntry` | Shared repo drain rows on `Overview` showing `progress.noAuto` chips + inline "Allow" action (and manual bead-id allow input when needed). |
| Standalone clear exhausted | `POST /api/v1/clients/{clientId}/clear-exhausted` | `{"runId": string, "reason?": string <= 256B}` | `200 {"cleared": true}` | `ActiveWork` Needs attention rows (live client, exhausted runs); graceful message on `501 unsupported`. |
| Standalone add drain | `POST /api/v1/clients/{clientId}/drain-add` | `{"beadId": string, "reason?": string <= 256B}` | `200 {"admitted": true}` | `ClosedDrains` header/form on standalone live clients (and quick "Drain" action on `Backlog` rows); graceful message on `501 unsupported`. |
| Standalone kill worker pane | `POST /api/v1/clients/{clientId}/kill-pane` | `{"runId": string, "paneId?": string, "reason?": string <= 256B}` | `200 {"killed": true}` | `ActiveWork` run rows with a pane on live clients; `ConfirmDialog` with optional reason; graceful message on `501 unsupported` / `503 unavailable`. |

### 5.4 Screen-by-Screen Revamp Highlights
- **Overview (`/`):** Top KPI summary strip (live clients, active runs, needing attention, pending questions/approvals, live supervisors), concise Supervisors strip, clear visual separation between **Shared Hub Repositories** (collapsible/structured drain + `noAuto` allow + lease abort + workers panels) and **Registered Loops** grid (with Forget action on stale cards).
- **RepoPage (`/repos/:client/:tab?`):** Compact repo header with metadata badges, Forget button when stale, WAI-ARIA tab bar with count badges:
  - `ActiveWork`: attention runs prioritized with semantic severity pills, Clear exhausted, Attach, and Kill pane (`ConfirmDialog`).
  - `ClosedDrains`: Add drain form (standalone live clients), responsive drain progress bars, closeout links with semantic danger badge on `release-failed`, `Closed (24h)` chips.
  - `Backlog`: top-level epics on load, instant search bar + quick Drain / Request research actions where eligible.
  - `Questions`: `QuestionCard` with clear option pills + `Cmd/Ctrl+Enter` submit; **Research approvals render `ApprovalView.findings` inline** (finding ID, severity badge, title, status); Research pending + eligible table.
  - `Benchmarks`: Side-by-side baseline/run picker, responsive Arm comparison table, **interactive accessible `ParetoChart`** (SVG using theme CSS variables, greedy label de-collision, keyboard-focusable points with synced hover/focus tooltip & table row highlight), candidate-vs-baseline diff.
- **Supervisors (`/supervisors`, `/supervisors/:id`):**
  - List view: status, managed runtime stats (context bar, pending approvals, active questions, subagents), Delete action on stale supervisors (`ConfirmDialog`).
  - Detail workstation (`/supervisors/:id`): **2-column responsive layout** (`lg:grid-cols-[minmax(0,1fr)_380px]`):
    - Primary column: **Chat & wakes stream** with smart auto-scroll (pins to bottom when user is near bottom, shows "Jump to latest" pill when scrolled up), safe lightweight markdown/code block renderer (`MarkdownMessage.tsx`, zero raw HTML injection), `Cmd/Ctrl+Enter` composer, plus Status snapshot panel.
    - Sticky right rail: **Context meter & controls** (`ConfirmDialog` for Recycle and Self-Release, zero `window.confirm()`), **Pending approvals** (fixed semantic danger badge replacing missing `.badge.err`, structured deploy blast-radius callout), **Active worker questions**, **In-flight subagents**, and **Active skills & plugins**.
- **Terminals (`/terminals`, `/terminals/:client/:machine/:terminal`) & Tokens (`/tokens`):**
  - `Terminals`: `ConfirmDialog` for **both** Kill and Remove (replacing `window.confirm()` and unconfirmed Kill), theme-synced `TerminalView.tsx` xterm.js colors, responsive card/table layout.
  - `Tokens`: `ConfirmDialog` for Revoke, accessible copy-once secret callout with `aria-live="polite"`, clear inline validation.

---

## 6. Failure Modes & Mitigations

| Failure Mode | Mitigation |
|---|---|
| `go:generate` tries to download Chromium in offline/sandboxed Go builds | `build.sh` keeps `npm ci --ignore-scripts` and never invokes Playwright; Chromium install lives strictly in `mise run hubui:verify` and CI's `web-and-harness` job. |
| Pre-`0.14.0` global `lotan` binary rejects unknown `[ux]` table in `.lotan/adapters/lifecycle.toml` | `[ux]` is omitted from `.lotan/adapters/lifecycle.toml` (defaults live in `resolveUX`); `tehomio/lotan` adds `[ux]` to `.agents/lifecycle.toml` in `T4` after `T1` merges. |
| Playwright verification silently skipped when browser/MCP is missing | `lotan-ux-verify` and Build `ux-verify` are strictly fail-closed: missing Playwright on `web`/`hybrid` or missing `verify_command` on `native`/`tui`/`hybrid` blocks the step and escalates to `human`. |
| XSS via streaming supervisor markdown chat | `MarkdownMessage.tsx` parses headings/lists/bold/inline-code/fenced-code into React elements directly with zero `dangerouslySetInnerHTML`. |
| Playwright E2E flakes on timing/network | Deterministic mocked Hub SSE + REST fixtures in `internal/hubui/web/e2e/fixtures.ts` served against local `vite preview`; zero dependency on live `lotan-server` or external network. |
| Sibling Jaccard collision in `go:personas:lint` or `go:skills:lint` | Distinct verb-anchored descriptions with explicit exclusion boundaries; only 2 advertised skills (`lotan-ux`, `lotan-ux-verify`) while 4 sub-skills use `disable-model-invocation: true`. Verified directly by `mise run go:personas:lint` and `mise run go:skills:lint`. |

**Rollback:** Phase 1 is purely additive (`ux-designer`, `lotan-ux*`, optional `[ux]` lifecycle table, fast-no-op `ux-verify` step). Phase 2 touches only `internal/hubui/web/` (zero Go/proto wire changes), CI/mise verify task, and docs. Reverting the epic cleanly restores `v0.13.2` behavior with zero migration.

---

## 7. Testing Strategy (Aligned with `docs/testing.md`)

All tests verify observable behavior through public contracts and native static validators; zero tests assert Markdown prose, file existence, or static config inventories.

- **Go behavioral tests (`go test ./internal/lifecycleconfig/... ./internal/cli/...`):**
  - `internal/lifecycleconfig/ux_test.go`: default absent `[ux]` (inactive, no `ux-designer` in `package_owners`); `Core -> Global -> Repo -> HomeLocal` layering, clearing strings with `""` and `paths` with `[]`; `package_owners` automatic `ux-designer` binding; duplicate `ux-designer` clash refusal against `overlay.toml`; validation refusals naming exact `ux.<key>` (missing `surface` with `paths`, missing `verify_command` for `native`/`tui`/`hybrid`, invalid `surface` enum, traversal/absolute `paths`/`screenshot_dir`, non-http(s) or userinfo `preview_url`, control chars, unknown keys).
  - `internal/cli/testdata/status-lifecycle.golden`: updated for the `ux [core]: ...` line in `renderLifecycle`.
- **Native static & asset corpus validators:**
  - `mise run go:adapters:check`, `mise run go:personas:lint`, `mise run go:skills:lint` (including offline `tests/test_*.py` for `lotan-ux` and `lotan-ux-verify`), `mise run go:standards:check`, `mise run go:context:lint`, `mise run repo:lint`, `mise run go:test`, `mise run go:lint`.
- **Hub UI unit/component behavioral tests (`mise run hubui:test` — Vitest + Testing Library):**
  - Updated & expanded tests in `internal/hubui/web/test/` covering: theme persistence, Sign out (`DELETE /api/v1/auth/session`), Forget stale client, Delete stale supervisor, Allow `no-auto` drain, Clear exhausted / Add drain / Kill pane, accessible `ConfirmDialog` (asserting `window.confirm` is never invoked), inline research approval findings, fixed dangerous deploy badge, command palette navigation, and streaming markdown rendering without HTML injection.
- **Hub UI E2E + Accessibility verification (`mise run hubui:verify` — `@playwright/test` + `@axe-core/playwright`):**
  - Deterministic mocked Hub SSE + REST fixtures covering all routes (`/`, `/repos/:client/{,drains,backlog,questions,benchmarks}`, `/supervisors`, `/supervisors/:id`, `/terminals`, `/tokens`, and `AuthGate`) across desktop (`1440x900`) and mobile (`390x844`) viewports in both Dark and Light themes: zero uncaught `console.error` / `pageerror`, zero serious/critical WCAG 2.2 AA `axe-core` violations, keyboard navigation & command palette, and deterministic screenshots written to `internal/hubui/web/test-results/screenshots`.
