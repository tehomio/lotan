# lotan/worker Specification Delta

## ADDED Requirements

### Requirement: User-scoped `SupervisorSkill` fingerprinting outside repository scope
When `prompts.Resolve(cfg)` is called with an empty `cfg.RepoRoot` (outside any repository), `CoreRoot(cfg)` SHALL resolve to `~/.lotan/user-assets`, overlay discovery SHALL scan `~/.lotan/overlay/skills/` without reading the current working directory, and custom plugin skill paths SHALL include only absolute or `~`-expanded regular files (ignoring relative paths).

#### Scenario: Out-of-repo skill edit moves `SupervisorSkill` fingerprint without reading CWD
- **WHEN** `prompts.Resolve` runs with `RepoRoot == ""` while the process working directory contains an unrelated `.lotan/skills/lotan-supervisor.md`
- **THEN** the fingerprint hashes only `~/.lotan/user-assets/.lotan/skills/lotan-supervisor*.md`, `~/.lotan/overlay/skills/`, and `~`-expanded enabled custom plugin skills, ignores the working directory, and changes when any of those user-scope files is modified

### Requirement: Conductor-side local multiplexer screen hashing for `PaneDigest`
A `lotan loop` conductor answering `Request.pane_digest` SHALL capture active worker pane screens locally through its configured multiplexer (`herdr-core`, `tmux`, or `zellij`), hash the screen text to lowercase 64-hex SHA-256 in memory, discard the raw text immediately, and report an empty digest for gone panes or `headless` multiplexers.

#### Scenario: Conductor hashes local multiplexer pane screen without exporting raw bytes
- **WHEN** a conductor running on `herdr-core`, `tmux`, or `zellij` receives `Request.pane_digest` for an active run holding a live pane
- **THEN** it reads the pane via `DumpScreen`, returns only `run_id`, `pane_id`, `sha256`, and `pending_question`, and returns an empty `sha256` if the pane is gone or the backend is `headless`
