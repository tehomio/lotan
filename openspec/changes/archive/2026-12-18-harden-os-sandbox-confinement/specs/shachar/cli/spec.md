# shachar/cli Specification Delta

## MODIFIED Requirements

### Requirement: Zero-commit stealth onboarding (`shachar init --stealth`)
`shachar init --stealth` SHALL initialize a repository in zero-commit mode under `~/.shachar/`, recording `[repo] mode = "stealth"` and `[tracker] shape = "local"` in `~/.shachar/repos/<key>/config.toml` without modifying any file inside the repository checkout. When `bwrap` (Linux) or `sandbox-exec` (macOS) is detected, it SHALL also record `[worker.sandbox] backend = "auto"` if unset; otherwise it SHALL leave `backend` unset and emit a `sandbox_warning`.

#### Scenario: `shachar init --stealth --yes` writes zero files inside the repository
- **WHEN** an operator runs `shachar init --stealth --yes` inside a clean git repository on a host with `bwrap` or `sandbox-exec` on PATH
- **THEN** the command exits `0`, reports `mode: stealth`, records `[worker.sandbox] backend = "auto"` in `~/.shachar/repos/<key>/config.toml`, and creates no files or `.gitignore` edits inside the repository root

#### Scenario: `shachar init --stealth --yes` warns cleanly when no OS sandbox binary is present
- **WHEN** an operator runs `shachar init --stealth --yes` on a host lacking `bwrap` and `sandbox-exec`
- **THEN** the command exits `0`, does not write a broken `backend = "auto"`, and emits a clear warning naming `[worker.sandbox] backend` in text and JSON (`sandbox_warning`) output

## ADDED Requirements

### Requirement: Sandbox posture verification and stealth startup warnings
In repository and stealth scopes (excluding `--user`), `shachar verify` SHALL emit a non-fatal `sandbox` warning (`ok: true`, exit `0`) when stealth mode runs with `[worker.sandbox] backend = "none"`, and SHALL fail with a `sandbox` finding (`ok: false`, exit `1`) when any configured non-`none` backend fails host validation. `shachar loop`, `shachar serve`, and `shachar attach` SHALL emit one stderr warning line on startup when stealth mode runs with `backend = "none"`.

#### Scenario: `shachar verify` warns without failing on unsandboxed stealth repo
- **WHEN** a stealth repository has `[worker.sandbox] backend = "none"` and all assets and tiers are clean
- **THEN** `shachar verify` prints a `warning [sandbox]:` line, sets `ok: true` with a `sandbox` entry in `warnings`, and exits `0`

#### Scenario: `shachar verify` fails exit 1 on broken configured sandbox
- **WHEN** a repository configures `[worker.sandbox] backend = "bwrap"` on a host without `bwrap`, or `[worker.sandbox] backend = "auto"` with `network = "proxy-only"` and no upstream proxy
- **THEN** `shachar verify` prints a `refused [sandbox]:` finding, sets `ok: false` in JSON, and exits `1`

#### Scenario: `loop`, `serve`, and `attach` warn once on stderr when stealth mode runs unsandboxed
- **WHEN** `shachar loop`, `shachar serve`, or `shachar attach` starts in a stealth repository with `[worker.sandbox] backend = "none"`
- **THEN** it writes one warning line to stderr naming `[worker.sandbox] backend = "none"` and continues normally

### Requirement: Worker CLI confinement resilience
Worker-invoked CLI subcommands (`report`, `pr`, `done`, `blocked`, `exhausted`, `ask`, `molecule`) SHALL succeed when `~/.shachar/config.toml` and `~/.shachar/repos/<key>/config.toml` are absent or unreadable and `$TEVEL_SCHEDULER_REPO` + `$TEVEL_SCHEDULER_STATE_DIR` are supplied. `shachar molecule` SHALL read ignored beads from the `_scheduler` journal directly without enumerating sibling run directories under `<StateDir>/runs/`.

#### Scenario: Worker CLI subcommands succeed inside a confined sandbox
- **WHEN** `shachar report`, `shachar pr`, `shachar done`, `shachar ask`, or `shachar molecule` runs with `$TEVEL_SCHEDULER_REPO`, `$TEVEL_SCHEDULER_STATE_DIR`, and `$TEVEL_SCHEDULER_RUN` set while `~/.shachar/config.toml` and sibling run directories under `<StateDir>/runs/` are unreadable
- **THEN** each command records its journal event cleanly and exits `0`
