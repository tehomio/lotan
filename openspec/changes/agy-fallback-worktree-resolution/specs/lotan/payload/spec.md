# lotan/payload Specification Delta

## MODIFIED Requirements

### Requirement: Three-layer overlays with opt-in `append` and `override` modes
`internal/overlay` and `internal/adapters` SHALL compose `~/.lotan/overlay/` → `.agents/overlay/` → `~/.lotan/repos/<key>/overlay/`. Entries default to `add` (no shadowing); `append` and `override` SHALL inline persona bodies into both `.agents/agents/<name>.md` and `.agents/agy-agents/agy-<name>.md` keeping markers and read-only review tools. `scripts` stay `add`-only; committed overlays SHALL NOT remove `edit`/`write` exclusions on `role == "review"` personas.

#### Scenario: Global and home-local append addenda compose in layer order
- **WHEN** `~/.lotan/overlay/` appends an enterprise checklist to `review-senior-engineer` (`mode = "append"`) and `~/.lotan/repos/<key>/overlay/` appends repo-specific criteria (`mode = "append"`)
- **THEN** both `.agents/agents/review-senior-engineer.md` and `.agents/agy-agents/agy-review-senior-engineer.md` inline the core body followed by the global addendum and then the home-local addendum

#### Scenario: Untrusted repo overlay cannot grant write tools to read-only review personas
- **WHEN** a committed `.agents/overlay/overlay.toml` declares `mode = "override"` for any core persona with `role == "review"` in `adapter.toml` omitting `edit`/`write` from `exclude_tools`
- **THEN** `adapters.RenderRepo` refuses the overlay with an overlay refusal error

#### Scenario: Composed Antigravity review adapter retains read-only tools
- **WHEN** a persona overlay uses `mode = "append"` or `mode = "override"` on a core `role == "review"` persona
- **THEN** `.agents/agy-agents/agy-<name>.md` includes `GeneratedMarker`, `<!-- lotan-overlay-{append,override}: ... -->`, and only read-only review tools

## ADDED Requirements

### Requirement: User-scope Gemini plugin carries inlined canonical `agy` persona agents
`internal/adapters` SHALL render every canonical `.lotan/personas/*.md` (excluding the `lotan-research` skill) to `.lotan/harness/gemini/plugins/lotan/agents/agy-<name>.md` with its frontmatter-stripped body inlined directly and no repo-relative `.lotan/personas/` pointer. `ScopeUser` SHALL install, refresh, and verify these under `~/.gemini/config/plugins/lotan/agents/agy-<name>.md`.

#### Scenario: User-scope Gemini plugin carries inlined canonical `agy` persona agents
- **WHEN** `lotan init --user --yes` (or `lotan update --user`) runs
- **THEN** `~/.gemini/config/plugins/lotan/agents/agy-<name>.md` is written for every canonical persona in `.lotan/personas/*.md` with `GeneratedMarker`, role-appropriate `tools`, and the inlined canonical body (containing no repo-relative `.lotan/personas/` pointer), and `agy-lotan-research.md` is not written there

### Requirement: Tracked repo-scope `.agents/agy-agents/` and legacy `.lotan/agy-agents/` retirement
`.lotan/adapters/adapter.toml` SHALL set `[targets.agy] personas = ".agents/agy-agents/agy-{name}.md"` and `.agents/agents.json` SHALL reference `.agents/agy-agents`, with a worktree fallback hint to `~/.lotan/personas/<name>.md` stripped in stealth renders. `ScopeRepo` verification SHALL flag marker-bearing `.lotan/agy-agents/agy-*.md` as `Unexpected` (ignoring unmarked files), and reconciliation SHALL unlink them via `O_NOFOLLOW` + inode/ctime checks once `.agents/agy-agents/` matches.

#### Scenario: Repository-scope render places tracked `agy` agents under `.agents/agy-agents/` and updates `.agents/agents.json`
- **WHEN** `adapters.Render` (or `mise run go:adapters:render`) runs for a repository
- **THEN** `.agents/agy-agents/agy-<name>.md` is emitted for every canonical and overlay persona plus `agy-lotan-research.md`, and `.agents/agents.json` lists `.agents/agy-agents` (not `.lotan/agy-agents`)

#### Scenario: Legacy generated `.lotan/agy-agents/` files are flagged by verify and retired safely on reconcile
- **WHEN** a repository checkout still contains a marker-bearing `.lotan/agy-agents/agy-mid-engineer.md` and an unmarked user file `.lotan/agy-agents/custom.md`
- **THEN** `lotan verify` flags `.lotan/agy-agents/agy-mid-engineer.md` as `Unexpected` while ignoring `custom.md`, and `lotan update --assets-only` removes `agy-mid-engineer.md` (recording it in `Removed`) once `.agents/agy-agents/agy-mid-engineer.md` matches on disk while leaving `custom.md` untouched

### Requirement: User-scope Pi persona agents under `$PI_CODING_AGENT_DIR/agents/lotan/`
`internal/adapters` SHALL render every canonical `.lotan/personas/*.md` to `.lotan/harness/pi/agents/lotan/<name>.md` with full Pi frontmatter and its frontmatter-stripped body inlined directly. `ScopeUser` SHALL install, refresh, and verify these under `$PI_CODING_AGENT_DIR/agents/lotan/<name>.md` using harness write rules (`0700` dirs, `O_NOFOLLOW`, atomic rename). `verify --user` SHALL judge unexpected files only inside `agents/lotan/`, leaving sibling user agents untouched.

#### Scenario: User-scope install writes inlined Pi personas without touching user-owned Pi agents
- **WHEN** `$PI_CODING_AGENT_DIR/agents/custom.md` already exists and `lotan init --user --yes` runs
- **THEN** `$PI_CODING_AGENT_DIR/agents/lotan/<name>.md` is written for every canonical persona with its body inlined, `$PI_CODING_AGENT_DIR/agents/custom.md` is untouched, and `lotan verify --user` exits `0`

#### Scenario: Stray file inside `$PI_CODING_AGENT_DIR/agents/lotan/` fails `verify --user` while sibling custom agent passes
- **WHEN** `$PI_CODING_AGENT_DIR/agents/custom.md` and `$PI_CODING_AGENT_DIR/agents/lotan/stray.md` both exist
- **THEN** `lotan verify --user` reports `$PI_CODING_AGENT_DIR/agents/lotan/stray.md` as `Unexpected`, exits non-zero, and does not report or modify `custom.md`
