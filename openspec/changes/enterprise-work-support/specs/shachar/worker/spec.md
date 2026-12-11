# shachar/worker Specification Delta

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
The scheduler SHALL support pluggable `HarnessAdapter` implementations for `pi`, `claude`, `codex`, and `generic` (`[worker] harness`), replacing the Pi-only command restriction. Non-Pi harnesses and stealth-mode runs SHALL resolve `{model}`, `{effort}`, and enterprise `[providers.*]` environment variables directly from the layered `tiers.Ladder` while still enforcing the orchestrator floor.

#### Scenario: Claude Code and Codex worker commands pass validation and receive provider env
- **WHEN** `[worker] harness = "claude"` with `command = ["claude", "--model", "{model}", "-p", "{grants}"]` and a Bedrock provider binding in `~/.shachar/tiers.toml`
- **THEN** the scheduler validates the command, resolves the orchestrator binding from `tiers.Ladder`, injects `CLAUDE_CODE_USE_BEDROCK=1` and `AWS_REGION`, and spawns the worker

### Requirement: Dynamic gate-aware `{grants}` and gate-aware reaping
The scheduler SHALL render `{grants}` from the run's resolved `lifecycle.toml` `terminal_gate` (preserving byte-identical `config.GrantsSentence` for `merged-pr` and forbidding merge for `ready-pr`, `draft-pr`, and `commit`). When `reap.require_pr_merged` is enabled, reaping SHALL enforce the completion condition matching the run's resolved `terminal_gate` rather than requiring a merged PR for non-merge gates.

#### Scenario: Ready-PR gate forbids merge in `{grants}` and allows reaping on open non-draft PR
- **WHEN** `lifecycle.toml` sets `terminal_gate.default = "ready-pr"` and `reap.require_pr_merged = true`
- **THEN** the spawned worker's `{grants}` instructs it to mark the PR ready and NOT merge it, and reaping succeeds once the bead closes with an open non-draft PR whose CI is not failing

### Requirement: Native macOS limits/pressure and `tmux` / `headless` multiplexers
On `darwin/arm64`, `internal/limits` SHALL apply niceness via direct `unix.Getpriority`/`Setpriority` (dropping CPU affinity cleanly), and `internal/pressure` SHALL read Darwin `sysctl`/VM stats and memory pressure into `Snapshot`. `internal/multiplexer` SHALL also support `tmux` (auto-detected via `$TMUX` after `herdr-core`/`herdr`/`zellij`) and `headless` (zero-mux detached subprocess backend with persistent state and rolling logs).

#### Scenario: Headless backend runs full tick lifecycle without a terminal multiplexer
- **WHEN** `[multiplexer] backend = "headless"` runs in an environment with neither `ZELLIJ`, `HERDR_ENV`, `HC_TERMINAL_ID`, nor `TMUX`
- **THEN** `RequireInside` succeeds, `NewPane` spawns a tracked detached worker process with rolling log capture for `DumpScreen`, and `ClosePane` terminates it cleanly
