# lotan/cli Specification Delta

## MODIFIED Requirements

### Requirement: Zero-commit stealth onboarding (`lotan init --stealth`)
`lotan init --stealth` SHALL initialize a repo in zero-commit mode under `~/.lotan/`, recording `[repo] mode = "stealth"` and `[tracker] shape = "local"` in `~/.lotan/repos/<key>/config.toml` without modifying the checkout. When `bwrap` or `sandbox-exec` is detected, it SHALL record `[worker.sandbox] backend = "auto"` if unset, plus `network = "isolated"` if unset on Linux when `pasta` is also detected; otherwise it SHALL leave `backend` unset and emit a `sandbox_warning`.

#### Scenario: `lotan init --stealth --yes` writes zero files inside the repository
- **WHEN** an operator runs `lotan init --stealth --yes` inside a clean git repository on a host with `bwrap` or `sandbox-exec` on PATH
- **THEN** the command exits `0`, reports `mode: stealth`, records `[worker.sandbox] backend = "auto"` in `~/.lotan/repos/<key>/config.toml`, and creates no files or `.gitignore` edits inside the repository root

#### Scenario: `lotan init --stealth --yes` sets `network = "isolated"` on Linux when `bwrap` and `pasta` are present
- **WHEN** an operator runs `lotan init --stealth --yes` inside a clean git repository on Linux with both `bwrap` and `pasta` on `PATH`
- **THEN** `~/.lotan/repos/<key>/config.toml` holds a single `[worker.sandbox]` table with `backend = "auto"` and `network = "isolated"` (leaving any existing `network` untouched) and output reports `sandbox_network`

#### Scenario: `lotan init --stealth --yes` warns cleanly when no OS sandbox binary is present
- **WHEN** an operator runs `lotan init --stealth --yes` on a host lacking `bwrap` and `sandbox-exec`
- **THEN** the command exits `0`, does not write a broken `backend = "auto"`, and emits a clear warning naming `[worker.sandbox] backend` in text and JSON (`sandbox_warning`) output

### Requirement: Sandbox posture verification and stealth startup warnings
In repository and stealth scopes (excluding `--user`), `lotan verify` SHALL emit a non-fatal `sandbox` warning (`ok: true`, exit `0`) when stealth mode runs with `[worker.sandbox] backend = "none"`, and SHALL fail with a `sandbox` finding (`ok: false`, exit `1`) when any configured non-`none` backend or network posture fails host validation. `lotan loop`, `lotan serve`, and `lotan attach` SHALL warn once on stderr when stealth mode runs with `backend = "none"`.

#### Scenario: `lotan verify` warns without failing on unsandboxed stealth repo
- **WHEN** a stealth repository has `[worker.sandbox] backend = "none"` and all assets and tiers are clean
- **THEN** `lotan verify` prints a `warning [sandbox]:` line, sets `ok: true` with a `sandbox` entry in `warnings`, and exits `0`

#### Scenario: `lotan verify` fails exit 1 on broken configured sandbox
- **WHEN** a repository configures `[worker.sandbox] backend = "bwrap"` on a host without `bwrap`, or `[worker.sandbox] backend = "auto"` with `network = "proxy-only"` and no upstream proxy
- **THEN** `lotan verify` prints a `refused [sandbox]:` finding, sets `ok: false` in JSON, and exits `1`

#### Scenario: `lotan verify` fails exit 1 on unsupported `network = "isolated"` or hub `allow_host_ports`
- **WHEN** a repository configures `network = "isolated"` without `pasta` (or on macOS `sandbox-exec`), or sets `allow_host_ports` containing the local `lotan-server` port
- **THEN** `lotan verify` prints a `refused [sandbox]:` finding, sets `ok: false` in JSON, and exits `1`

#### Scenario: `loop`, `serve`, and `attach` warn once on stderr when stealth mode runs unsandboxed
- **WHEN** `lotan loop`, `lotan serve`, or `lotan attach` starts in a stealth repository with `[worker.sandbox] backend = "none"`
- **THEN** it writes one warning line to stderr naming `[worker.sandbox] backend = "none"` and continues normally
