# Design: Architecture Documenter Persona, Modular Skill Family, and Miro Sync

## Context & Grounding

- **Lifecycle config resolver (`internal/lifecycleconfig/`):**
  - `resolve.go:93-104` defines `Effective` serialized directly into `lotan --json status` (`internal/cli/board_cmd.go:158`).
  - `validate.go:72-106` validates raw decoded TOML maps with case-sensitive keys mirroring `.lotan/schemas/lifecycle.schema.yaml`.
  - `release.go:17-86` and `hooks.go:75-104` establish the pattern for layered table resolution (`Core -> Global -> Repo -> HomeLocal`) with per-field `Point[T]` source attribution.
  - `internal/cli/lifecycle_report.go:90-115` prints each resolved lifecycle section in `lotan status`, covered by `internal/cli/status_lifecycle_test.go:49` (`testdata/status-lifecycle.golden`).
- **Persona & adapter system (`internal/adapters/`, `internal/personastd/`):**
  - Core personas live in `.lotan/personas/<name>.md` and are registered in `.lotan/adapters/adapter.toml` (`[descriptions]`, `[roles]`, `[persona.pi.<name>]`), `.lotan/adapters/tiers.toml`, and `.lotan/adapters/agy-tiers.toml`.
  - `internal/personastd/standards.toml` enforces canonical XML sections (`<role>`, `<boundaries>`, `<workflow>`, `<escalation>`), description <= 380 chars target (500 hard) with explicit exclusion cue, sibling description Jaccard < 0.50, body <= 110 lines target (200 hard), valid escalation targets, and no redundant prose tier claims.
  - `.lotan/personas/technical-writer.md:23-24` currently bans root `ARCHITECTURE.md`.
- **Owned skill system (`internal/skilllint/`, `internal/skillstd/`, `internal/adapters/skill.go`):**
  - `internal/skilllint/owned.go:54-75` discovers every top-level `<name>.md` under `.lotan/skills/` (no `lotan-` prefix required; `name-grammar` allows `^[a-z0-9]+(-[a-z0-9]+)*$`, 1-64 chars) and maps it to `.agents/skills/<name>/SKILL.md`.
  - `internal/adapters/skill.go:67-97` forwards YAML frontmatter `description` (and optional `disable-model-invocation`) from `.lotan/skills/<name>.md` into the generated wrapper.
  - `internal/skillstd/standards.toml` enforces canonical XML sections (`<when-to-use>`, optional `<inputs>`, `<workflow>`, optional `<outputs>`, `<stop-conditions>`, optional `<references>`), description <= 350 chars target with third-person voice and anti-trigger, sibling description Jaccard < 0.55 (we target <= 0.50), body <= 250 lines target (< 500 hard), 1-hop `resource-reachability` under `.lotan/skills/<name>/references/`, and `links-valid` against repo root.
  - `internal/payload/archive/archive.go:43` bundles the entire `.lotan/skills` directory into `payload.tar.gz`.
- **Build formulas (`.beads/formulas/lotan-build-direct.formula.toml`, `.beads/formulas/lotan-build.formula.toml`):**
  - Both lanes read `lotan --json status | jq .lifecycle` once at `intake-claim` and record `gate=<g>`.
  - Both lanes finish at `deploy-close` after `merge`, making `deploy-close` the exact post-merge point where `gate == merged-pr` is guaranteed.

## Architecture Decisions

### 1. Lifecycle Configuration (`[architecture]` and `[architecture.miro]`)

Extend `.lotan/schemas/lifecycle.schema.yaml`, `.lotan/adapters/lifecycle.toml`, and `internal/lifecycleconfig/` with an optional `[architecture]` table.

#### TOML Surface

```toml
# Core default (.lotan/adapters/lifecycle.toml)
[architecture]
path = "ARCHITECTURE.md"

[architecture.miro]
enabled = false
```

```toml
# Example repository override (.agents/lifecycle.toml — e.g. tehomio/lotan)
[architecture]
path = "ARCHITECTURE.md"
guidance = "Client/server architecture (`lotan` CLI/scheduler and `lotan-server` hub) and server/harness dependencies. Document error-handling strategy in ARCHITECTURE.md, not on the Miro board."

[architecture.miro]
enabled = true
mode = "shared-board"
board_url = "https://miro.com/app/board/uXjVEDAiQ5U=/"
section = "lotan"
```

#### Go Types (`internal/lifecycleconfig/architecture.go`)

```go
// Architecture is the resolved [architecture] documentation and diagram policy.
type Architecture struct {
	Path     Point[string]  `json:"path"`
	Guidance Point[*string] `json:"guidance,omitempty"`
	Miro     Miro           `json:"miro"`
}

// Miro is the resolved [architecture.miro] board sync policy.
type Miro struct {
	Enabled  Point[bool]    `json:"enabled"`
	Mode     Point[*string] `json:"mode,omitempty"`
	BoardURL Point[*string] `json:"board_url,omitempty"`
	Section  Point[*string] `json:"section,omitempty"`
}
```

Add `Architecture Architecture` (`json:"architecture"`) to `Effective` in `internal/lifecycleconfig/resolve.go`.

#### Layering & Validation Rules

- **Precedence:** Standard `Core -> Global -> Repo -> HomeLocal` (field-by-field overwrite, each field keeping its `Point[T].Source`). No per-bead label narrowing.
  - Because `HomeLocal` overrides `Repo`, an operator can disable Miro locally (`[architecture.miro] enabled = false`) or redirect `board_url` / `section` on a specific workstation without modifying committed config.
- **`architecture.path`:** Non-empty string, default `"ARCHITECTURE.md"`. Must be a clean repository-relative path: reject leading `/`, Windows-style `\`, NUL/control characters, or any `..` path segment (naming `architecture.path`).
- **`architecture.guidance`:** Optional string (default `nil`). An empty string `""` in a higher layer clears a lower layer's guidance (yielding `Value: nil` with the clearing layer's `Source`, matching `optionalString`). Reject control characters other than `\n`/`\t`.
- **`architecture.miro.enabled`:** Boolean, default `false`.
- **`architecture.miro.mode`:** Enum `"shared-board"` | `"per-repo"`. Validated whenever set; required when effective `enabled == true` (refusal names `architecture.miro.mode`).
- **`architecture.miro.board_url`:** Absolute `https://` URL with non-empty host, no userinfo, and no control characters. Validated whenever set; required when effective `enabled == true` (refusal names `architecture.miro.board_url`).
- **`architecture.miro.section`:** Non-empty single-line string without control characters. Required when effective `enabled == true` and `mode == "shared-board"` (refusal names `architecture.miro.section`). Refused if non-empty when effective `enabled == true` and `mode == "per-repo"` (refusal names `architecture.miro.section`), preventing ambiguous config.
- **CLI rendering (`internal/cli/lifecycle_report.go`):**
  - `renderLifecycle` emits `architecture [<source>]: <json>` after `release`, where `<source>` is the highest-precedence layer that contributed any field of `Architecture` (mirroring `hooksSource`).
  - `lotan --json status` exposes `lifecycle.architecture` directly via `Effective`.
  - `lotan verify` automatically surfaces any `[architecture]` validation error as a `lifecycle` finding via `verifyLifecycle`.

### 2. Core Persona (`architecture-documenter`) & Boundary Split with `technical-writer`

- **New persona:** `.lotan/personas/architecture-documenter.md`
  - **Tier & effort:** `capable` / `medium` in `.lotan/adapters/tiers.toml`, with matching `gemini` (`gemini-4-neon-medium`, `medium`) and `claude` (`claude-opus-5-5-medium`, `medium`) entries in `.lotan/adapters/agy-tiers.toml`.
  - **Role (`adapter.toml`):** `author`; empty `[persona.pi.architecture-documenter]` (full read/write/edit/bash/MCP toolset needed for editing `ARCHITECTURE.md` and invoking Miro MCP).
  - **Scope & boundaries:**
    - Owns `ARCHITECTURE.md` (or configured `lifecycle.architecture.path.value`) and optional Miro architecture diagrams.
    - Invokes the matching `docs-arch-*` skill (`docs-arch-create`, `docs-arch-update`, `docs-arch-audit`, or `docs-arch-miro-sync`) for the assigned task.
    - Never edits source code, tests, OpenSpec archives, or `/docs/` narrative pages.
    - Never hardcodes repo-specific names or topologies in the persona prompt; reads `[architecture] guidance` from `lotan --json status | jq .lifecycle.architecture` and consults the archetype reference leaf.
    - Escalates code or architectural contract defects to `architect` or `pane`.
  - **Description (orthogonality):** Concise (<= 380 chars), explicit exclusion boundary ("Never edits source code, tests, OpenSpec archives, or `/docs/` narrative pages"), low vocabulary overlap (Jaccard < 0.50) with `technical-writer` and all other personas.
- **Updated `technical-writer` & documentation conventions:**
  - `.lotan/personas/technical-writer.md:23-24`: Remove `ARCHITECTURE.md` from the prohibited root docs list (keep `README.md`, `INFRASTRUCTURE.md`, `SECRETS.md`) and state that `ARCHITECTURE.md` is owned by `architecture-documenter`.
  - `.agents/docs/conventions/documentation.md`: Add one concise bullet stating that root `ARCHITECTURE.md` (or `lifecycle.architecture.path`) is owned by `architecture-documenter` under the `docs-arch-*` skill family, while `/docs/` remains owned by `technical-writer` and engineers.

### 3. Modular Skill Family (`docs-arch-{create,update,audit,miro-sync}`)

Decomposing into four focused owned skills avoids bloated single-skill context, keeps each cold-start procedure under ~120 lines, and gives each lifecycle phase (`bootstrap`, `pre-PR`, `audit`, `post-merge`) a crisp trigger and stop contract.

#### Shared Reference Placement (Verified Against `internal/skilllint`)

Place shared reference leaves under `.lotan/skills/docs-arch-create/references/`:
1. `writing-standard.md`:
   - **Software-adapted ASD-STE100 rules:** Active voice; <= 25 words per descriptive sentence; <= 20 words per procedural sentence; one idea or instruction per sentence; one consistent term per domain concept; no marketing fluff, hedging, or vague phrasal verbs.
   - **Google Developer Documentation Style Guide:** Sentence-case headings, direct precision, present tense, concrete file/symbol references.
   - **Document blueprint (matklad + arc42 + C4):**
     1. **Purpose and system context (C4 Level 1):** 1–2 paragraph bird's-eye view, external actors, and upstream/downstream systems.
     2. **Containers and boundaries (C4 Level 2):** Binaries, services, stores, and protocols; explicit trust/process boundaries.
     3. **Core components and code map (C4 Level 3 / matklad):** Major packages/modules, what each owns, and where key invariants live (high-level focus; omit line-by-line internals unless strictly necessary to understand a cross-cutting constraint).
     4. **Cross-cutting contracts and error-handling strategy:** Error propagation, retry/backoff, fail-closed vs warn-and-continue boundaries, and durability invariants. **Always documented in `ARCHITECTURE.md`; never placed on Miro boards.**
     5. **Architectural invariants and non-goals:** Explicit boundaries that future changes must preserve.
2. `repo-archetypes.md`:
   - Generic repository archetypes (no hardcoded repo names in core persona prompts) with concrete structural patterns and sample `[architecture] guidance` strings for `.agents/lifecycle.toml`:
     - **Client/server CLI & hub tools** (e.g., scheduler CLI + hub server): emphasize client/server split, RPC/HTTP/file boundaries, harness/tracker/forge external dependencies; keep error-handling strategy in `ARCHITECTURE.md`, not Miro.
     - **Infrastructure & networking repositories** (e.g., Terraform/Ansible/Nix/GitOps homelab): emphasize network topology, VLAN/routing layers, host/cluster boundaries, and deployed applications/services.
     - **Modular monoliths with sub-runtimes** (e.g., core monolith + JVM/pack/plugin sub-runtimes): depict monolith modules inside one top-level container block with explicit inter-module dependencies called out; document sub-runtimes in `ARCHITECTURE.md` and include them on the Miro diagram only when they clarify external boundaries (architectural judgment).

`docs-arch-create.md` links both leaves directly (1 hop, satisfying `resource-reachability`). `docs-arch-update.md`, `docs-arch-audit.md`, and `docs-arch-miro-sync.md` link the needed leaf(ves) via `./docs-arch-create/references/<file>.md` (1 hop, satisfying `links-valid`, zero duplication).

#### Skill Roster & Non-Overlapping Descriptions (Pairwise Jaccard <= 0.50)

| Skill | Purpose | Anti-trigger | Links |
|---|---|---|---|
| `docs-arch-create` | Bootstrap a new `ARCHITECTURE.md` from scratch for a repository lacking one, using the STE100 + C4/arc42/matklad blueprint. | Not for updating an existing file on a PR branch, auditing drift, or syncing Miro boards. | `writing-standard.md`, `repo-archetypes.md` |
| `docs-arch-update` | Revise an existing `ARCHITECTURE.md` pre-PR on a branch when architectural boundaries, dependencies, or error handling change; fast no-op on trivial diffs. | Not for creating a missing file from scratch, running read-only audits, or pushing Miro diagrams. | `writing-standard.md`, `repo-archetypes.md` |
| `docs-arch-audit` | Read-only check of an existing `ARCHITECTURE.md` (and optional Miro board frame) against live code for drift, missing error handling, leaked internals, or STE100 violations. | Not for editing repository files or mutating Miro boards. | `writing-standard.md` |
| `docs-arch-miro-sync` | Publish or update high-level architecture diagrams on a configured Miro board (`shared-board` frame or `per-repo` board) via Canvas Composer SVG post-merge or on demand. | Not for editing `ARCHITECTURE.md` prose, auditing code, or running before PR merge. | `repo-archetypes.md` |

#### Miro Diagramming Protocol (inside `docs-arch-miro-sync.md`)

1. Read effective config from `lotan --json status | jq .lifecycle.architecture`. If `miro.enabled.value != true`, stop cleanly with a no-op note.
2. Probe Miro MCP availability by calling `canvas_get_canvas_composer_skill` (which also loads the current Canvas Composer SVG syntax rules) and `canvas_search` (`result_mode: "overview"`) on `miro.board_url.value`. If Miro MCP is unavailable, unauthenticated, or returns an error: emit a clear warning naming the failure and exit cleanly (non-blocking).
3. Target selection:
   - **`shared-board` mode:** Locate the existing frame matching `miro.section.value` via `canvas_search`. Never delete or modify any other frame or unrelated item on the board. If the section frame exists, read it via `canvas_read_as_svg` and update it in place via `canvas_update_from_svg`. If it does not exist, compute non-overlapping placement coordinates from the overview bounding boxes and create a dedicated named frame via `canvas_create_from_svg`.
   - **`per-repo` mode:** Inspect the board overview via `canvas_search`, read existing diagram items via `canvas_read_as_svg`, and update in place via `canvas_update_from_svg` (or create via `canvas_create_from_svg` on an empty board).
4. Diagram content rules:
   - Strictly high-level (C4 System Context / Container, plus Component only where essential, guided by `[architecture] guidance` and `repo-archetypes.md`).
   - Prefer clean Canvas Composer frames/shapes or `<foreignObject data-type="diagram">` Mermaid blocks per `canvas_get_canvas_composer_skill`.
   - **Never place error-handling prose, retry tables, or low-level code internals on the Miro board**; those live exclusively in `ARCHITECTURE.md`.
5. Post-write verification: re-read the updated frame/board overview with `canvas_search` to confirm the target frame exists and no unrelated frames were removed.

### 4. `/build` Lifecycle Wiring (Pre-PR + Post-Merge)

#### Architectural-Scope Check (Fast No-Op Gate)

A change is **architecturally significant** if the branch diff (`git diff --name-status origin/${LOTAN_PR_BASE_BRANCH:-main}...HEAD`) introduces, removes, or rewires any of:
- Binaries, services, deployable units, or sub-runtimes;
- Top-level packages/modules or cross-domain interfaces/contracts;
- External dependencies, protocols, storage/database schemas, or RPC/API surfaces;
- Security/trust boundaries or error-handling strategy.

Trivial edits (bug fixes within one package, test-only changes, formatting, comments, prose/doc tweaks outside architecture, dependency bumps with no boundary change) fail the check and exit immediately with zero subagent spawn.

#### Lane Wiring

- **`lotan-build-direct.formula.toml`:**
  - Add step `arch-docs` (`phase = "implement"`, `needs = ["implement"]`, `Persona: architecture-documenter`), and update `review-verify` to `needs = ["arch-docs"]`.
  - `arch-docs` runs the fast architectural-scope check first: if non-architectural (or `lifecycle.architecture.path.value` is absent and bootstrap was not requested), record `arch_changed=false` and close immediately without spawning `architecture-documenter`. Otherwise spawn `architecture-documenter` with `docs-arch-update`, commit in `{{run_worktree}}`, and record `arch_changed=true`.
  - `deploy-close` (`Persona: release-mechanic | architecture-documenter`): after `merge` succeeds and **only when** `gate == merged-pr`, `lifecycle.architecture.miro.enabled.value == true`, and `arch_changed=true` (or the merged diff touched `lifecycle.architecture.path.value`), spawn `architecture-documenter` with `docs-arch-miro-sync`. Any Miro MCP unavailability or error logs a warning in step notes and never blocks bead closeout.
- **`lotan-build.formula.toml`:**
  - Extend `docs-archive` (`Persona: technical-writer | architecture-documenter | workflow-mechanic`) by removing `docs/architecture.md` from `technical-writer`'s scope and assigning `lifecycle.architecture.path.value` to `architecture-documenter` with the same architectural-scope check: spawn `architecture-documenter` with `docs-arch-update` only when architectural scope changed, commit on `{{run_worktree}}`, and record `arch_changed=true|false` in step notes before `review-gate`.
  - Extend `deploy-close` (`Persona: release-mechanic | architecture-documenter`) with the identical post-merge Miro sync rule (`gate == merged-pr` + `miro.enabled == true` + `arch_changed=true` / `ARCHITECTURE.md` touched; warn-and-continue on Miro MCP errors).
- **`.lotan/workflows/lotan-build.md`:** Document the split-timing architecture doc + Miro sync rule under `## Cross-step SDLC rules`.

### 5. Bootstrap `tehomio/lotan`

- Update `.agents/lifecycle.toml` with `[architecture]` (`path = "ARCHITECTURE.md"`, client/server + error-handling `guidance`) and `[architecture.miro]` (`enabled = true`, `mode = "shared-board"`, `board_url = "https://miro.com/app/board/uXjVEDAiQ5U=/"`, `section = "lotan"`).
- Author `ARCHITECTURE.md` at the repository root following `docs-arch-create` (STE100 + Google Dev Docs Style Guide + matklad/arc42/C4):
  - System context (`lotan` CLI/scheduler, `lotan-server` hub, operator/harness/tracker/forge/OTLP boundaries);
  - Containers (`cmd/lotan`, `cmd/lotan-server`, embedded `hubui`, embedded `payload.tar.gz`, Dolt/beads tracker, local `~/.lotan` state);
  - Core components & code map (`internal/cli`, `internal/scheduler`, `internal/hub*`, `internal/worker`, `internal/adapters`, `internal/lifecycleconfig`, `internal/config`, `internal/telemetry`, `internal/update`);
  - Error-handling strategy (fail-closed config/trust boundaries vs non-fatal telemetry/Miro/notification boundaries, bounded retries, durable journal + tracker claims);
  - Architectural invariants and non-goals.

## Testing & Verification Strategy (Aligned with `docs/testing.md`)

- **Behavioral Go unit tests (`internal/lifecycleconfig/architecture_test.go`):**
  - Default resolution when `[architecture]` is absent (`path = "ARCHITECTURE.md"`, `guidance = nil`, `miro.enabled = false`).
  - Layer precedence across `Core -> Global -> Repo -> HomeLocal`, including `HomeLocal` disabling Miro (`enabled = false`) over `Repo` (`enabled = true`) and clearing `guidance = ""`.
  - Validation refusals naming the exact offending key: absolute/traversal `architecture.path`, invalid `miro.mode`, non-HTTPS or malformed `miro.board_url`, missing `mode`/`board_url` when `enabled = true`, missing `section` in `shared-board` mode, non-empty `section` in `per-repo` mode, unknown keys.
- **CLI status golden (`internal/cli/testdata/status-lifecycle.golden`):**
  - Update the existing golden test for the added `architecture` line in `renderLifecycle`.
- **Native static validators (zero prose/inventory tests):**
  - `mise run go:adapters:check`
  - `mise run go:personas:lint`
  - `mise run go:skills:lint`
  - `mise run go:standards:check`
  - `mise run go:context:lint`
  - `mise run repo:lint`
  - `mise run go:test` and `mise run go:lint`

## Risks & Mitigations

| Risk | Mitigation |
|---|---|
| Sibling description Jaccard warning between the four `docs-arch-*` skills or between `architecture-documenter` and `technical-writer` | Author distinct, verb-anchored descriptions with explicit anti-triggers; verify directly with `mise run go:skills:lint` and `mise run go:personas:lint`. |
| Unmerged PRs mutating live Miro boards | Strictly split timing: Miro sync runs only in `deploy-close` when `gate == merged-pr` and `arch_changed=true` / `ARCHITECTURE.md` changed. |
| Miro MCP unavailable in headless/sandboxed runs breaking `/build` | Non-blocking failure policy: `docs-arch-miro-sync` warns in step notes and exits cleanly on MCP unavailability or errors; `HomeLocal` can also set `miro.enabled = false`. |
| Shared Miro board accidental deletion of other repos' frames | `docs-arch-miro-sync` targets only the named `section` frame via `canvas_search` + `canvas_update_from_svg`, never deletes unrelated items, and re-verifies overview after write. |
