# shachar/worker Specification Delta

## MODIFIED Requirements

### Requirement: Backend selection (R7)
The backend SHALL be chosen by `--multiplexer` when given, otherwise by `[multiplexer] backend`, otherwise by auto-detection: `herdr-core` when `HC_TERMINAL_ID` is set, else `herdr` when `HERDR_ENV` is set, else `zellij` when `ZELLIJ` is set, else `tmux` when `TMUX` is set, else `zellij`. `headless` is selected explicitly via flag or config.

#### Scenario: Precedence
- **WHEN** the flag is `herdr` and the config says `zellij`
- **THEN** herdr is used
- **AND** with no flag, config `auto`, and `HERDR_ENV` set, herdr is used; with none of `HC_TERMINAL_ID`, `HERDR_ENV`, `ZELLIJ`, or `TMUX` set, zellij is used

#### Scenario: Auto prefers herdr-core inside an hc terminal
- **WHEN** there is no flag, the config says `auto`, and both `HC_TERMINAL_ID` and `HERDR_ENV` are present
- **THEN** herdr-core is used
- **AND** `--multiplexer herdr` or `[multiplexer] backend = "herdr"` still selects herdr in the same environment

#### Scenario: Auto-detection selects tmux when TMUX is set
- **WHEN** no `--multiplexer` flag is set, `[multiplexer] backend` is `"auto"`, `TMUX` is set, and `HC_TERMINAL_ID`, `HERDR_ENV`, and `ZELLIJ` are unset
- **THEN** the `tmux` backend is selected

### Requirement: Build pane model comes from the orchestrator persona
When `[worker] command` uses `{model}` or `{effort}`, the scheduler SHALL resolve `[worker] orchestrator_persona`'s binding from `<RenderedRoot>/.pi/settings.json` when using `pi` and that file exists, or directly from the layered `tiers.Ladder` for non-Pi harnesses (`claude`, `codex`, `generic`) or stealth fallback, enforcing `OrchestratorFloor` and refusing spawns missing a required binding.

#### Scenario: Labelled bead
- **WHEN** the scheduler starts a pane for a ready bead labelled `persona:junior-engineer` and the active binding gives `build-orchestrator` a model
- **THEN** `{model}` expands to `build-orchestrator`'s model and `run.spawned` records persona `build-orchestrator` with persona source `orchestrator`

#### Scenario: Unlabelled bead
- **WHEN** the candidate bead has no `persona:` label or two of them
- **THEN** the pane starts on the orchestrator persona's model exactly as for a labelled bead

#### Scenario: Orchestrator persona not in the active binding
- **WHEN** `[worker] command` uses `{model}` and the active binding has no entry for the persona `orchestrator_persona` names
- **THEN** the spawn is refused with a configuration error naming `[worker] orchestrator_persona`, that persona and the settings path, no pane is started and the claim is released

#### Scenario: Non-Pi harness resolves orchestrator model from layered tiers without `.pi/settings.json`
- **WHEN** `[worker] harness = "claude"` runs in a repo without `.pi/settings.json` and the layered `tiers.Ladder` binds `build-orchestrator`
- **THEN** `{model}` and `{effort}` expand from `tiers.Ladder`, `OrchestratorFloor` is enforced, and the pane spawns cleanly

## ADDED Requirements

### Requirement: Worker environment scrubbing
`worker.Run` SHALL scrub the inherited environment per `[worker.env_policy]`. Under default `mode = "scrub"`, only the baseline shell/toolchain/proxy/CA allowlist plus explicit `allow` entries (minus `deny`, which always wins) SHALL pass; ambient `AWS_*`, `VAULT_*`, `SSH_AUTH_SOCK`, and `KUBECONFIG` SHALL NOT be inherited unless allowlisted or set in `[worker.env]`. Under `mode = "inherit"`, the full ambient environment minus `deny` SHALL pass.

#### Scenario: Sensitive ambient credentials are stripped by default
- **WHEN** the parent environment contains `AWS_SECRET_ACCESS_KEY`, `VAULT_TOKEN`, `SSH_AUTH_SOCK`, and `HTTPS_PROXY` and `[worker.env_policy]` uses default `mode = "scrub"`
- **THEN** the spawned worker receives `HTTPS_PROXY` and does NOT receive `AWS_SECRET_ACCESS_KEY`, `VAULT_TOKEN`, or `SSH_AUTH_SOCK`

#### Scenario: Explicit deny overrides allow
- **WHEN** `allow = ["AWS_*"]` and `deny = ["AWS_SECRET_ACCESS_KEY"]`
- **THEN** `AWS_REGION` reaches the worker while `AWS_SECRET_ACCESS_KEY` is stripped

### Requirement: Pluggable OS sandbox wrapper
`worker.Run` SHALL support local-only `[worker.sandbox]` (`none`, `auto`, `sandbox-exec`, `bwrap`, or custom `command`). Sandboxed runs SHALL confine writes to the worktree, Git common dir, run state dir, tmpfs/`TMPDIR`, and `extra_rw_paths`, mask sensitive home credential dirs (`~/.ssh`, `~/.aws`, `~/.gnupg`, `~/.kube`), honor `network = "none"`, and fail closed if the requested sandbox binary is missing.

#### Scenario: Missing sandbox binary fails closed
- **WHEN** `[worker.sandbox] backend = "bwrap"` or `"auto"` is configured on a host lacking the required sandbox binary
- **THEN** the worker refuses to spawn with a configuration error rather than executing unsandboxed

### Requirement: Multi-harness worker execution
The scheduler SHALL support pluggable `HarnessAdapter` implementations for `pi`, `claude`, `codex`, and `generic` (`[worker] harness`), replacing the Pi-only command restriction for both Build and Research panes. Each adapter SHALL validate its command, inject enterprise `[providers.*]` environment variables, and mount stealth rendered adapter directories.

#### Scenario: Claude Code worker command passes validation and receives Bedrock env
- **WHEN** `[worker] harness = "claude"` with `command = ["claude", "--model", "{model}", "-p", "{grants}"]` and a Bedrock provider binding in `~/.shachar/tiers.toml`
- **THEN** the scheduler validates the command, injects `CLAUDE_CODE_USE_BEDROCK=1` and `AWS_REGION`, and spawns the worker

### Requirement: Dynamic gate-aware `{grants}` and gate-aware reaping
The scheduler SHALL render `{grants}` from the run's resolved `lifecycle.toml` `terminal_gate` (preserving byte-identical `config.GrantsSentence` for `merged-pr` and forbidding merge for `ready-pr`, `draft-pr`, and `commit`). When `reap.require_pr_merged` is enabled, reaping SHALL enforce the completion condition matching the run's resolved `terminal_gate` rather than requiring a merged PR for non-merge gates.

#### Scenario: Ready-PR gate forbids merge in `{grants}` and allows reaping on open non-draft PR
- **WHEN** `lifecycle.toml` sets `terminal_gate.default = "ready-pr"` and `reap.require_pr_merged = true`
- **THEN** the spawned worker's `{grants}` instructs it to mark the PR ready and NOT merge it, and reaping succeeds once the bead closes with an open non-draft PR whose CI is not failing

### Requirement: Native macOS limits/pressure and `tmux` / `headless` multiplexers
On `darwin/arm64`, `internal/limits` SHALL apply niceness via direct `unix.Getpriority`/`Setpriority` (dropping CPU affinity cleanly), and `internal/pressure` SHALL read Darwin `sysctl`/VM stats and memory pressure into `Snapshot`. `internal/tmux` and `internal/headless` SHALL implement `multiplexer.Client`, with `headless` tracking detached subprocesses in `<stateDir>/headless/panes.json` (`0600`) and rolling logs.

#### Scenario: Headless backend runs full tick lifecycle without a terminal multiplexer
- **WHEN** `[multiplexer] backend = "headless"` runs in an environment with neither `ZELLIJ`, `HERDR_ENV`, `HC_TERMINAL_ID`, nor `TMUX`
- **THEN** `RequireInside` succeeds, `NewPane` spawns a tracked detached worker process with rolling log capture for `DumpScreen`, and `ClosePane` terminates it cleanly
