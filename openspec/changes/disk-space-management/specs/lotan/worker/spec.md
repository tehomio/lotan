# lotan/worker Specification Delta

## MODIFIED Requirements

### Requirement: Worker environment scrubbing

`worker.Run` SHALL scrub inherited env per `[worker.env_policy]` (`mode = "scrub"` baseline + `allow` minus `deny`; `mode = "inherit"` minus `deny`), including `CARGO_TARGET_DIR` in the scrub baseline without forcing it when unset. Safe configured `CARGO_TARGET_DIR` paths SHALL be bound read-write in OS sandboxes. Local `[worker.env]` keys SHALL NOT match `env_policy.deny`, provider `harnessEnv` SHALL win over `[worker.env]`, and local `[release] mode = "command"` probes SHALL scrub env identically.

#### Scenario: Sensitive ambient credentials are stripped by default

- **WHEN** the parent environment contains `AWS_SECRET_ACCESS_KEY`, `VAULT_TOKEN`, `SSH_AUTH_SOCK`, and `HTTPS_PROXY` and `[worker.env_policy]` uses default `mode = "scrub"`
- **THEN** the spawned worker receives `HTTPS_PROXY` and does NOT receive `AWS_SECRET_ACCESS_KEY`, `VAULT_TOKEN`, or `SSH_AUTH_SOCK`

#### Scenario: Explicit deny overrides allow

- **WHEN** `allow = ["AWS_*"]` and `deny = ["AWS_SECRET_ACCESS_KEY"]`
- **THEN** `AWS_REGION` reaches the worker while `AWS_SECRET_ACCESS_KEY` is stripped

#### Scenario: Provider `harnessEnv` wins over colliding local `[worker.env]`

- **WHEN** local `[worker.env]` sets `AWS_REGION = "us-west-2"` and the active provider binding in `~/.lotan/tiers.toml` sets `region = "eu-west-1"`
- **THEN** `workerExtraEnv` exports `AWS_REGION=eu-west-1` to the worker

#### Scenario: Local command-mode release probe runs with scrubbed environment

- **WHEN** `~/.lotan/repos/<key>/lifecycle.toml` (`0600`) configures `[release] mode = "command"` and `command = "probe"`, the host environment holds `AWS_SECRET_ACCESS_KEY=secret`, and `[worker.env_policy]` uses default `mode = "scrub"`
- **THEN** `epiccloseout` runs `sh -c probe` with the five `LOTAN_*` variables and baseline scrubbed env, without `AWS_SECRET_ACCESS_KEY`

#### Scenario: `CARGO_TARGET_DIR` passes through scrub baseline and binds RW in sandbox when safe

- **WHEN** the parent environment or local `[worker.env]` sets `CARGO_TARGET_DIR=/var/tmp/cargo-shared` under default `mode = "scrub"` and `[worker.sandbox]` is enabled
- **THEN** the spawned worker receives `CARGO_TARGET_DIR=/var/tmp/cargo-shared` and the OS sandbox (`bwrap` or `sandbox-exec`) grants read-write access to `/var/tmp/cargo-shared`

#### Scenario: Unsafe `CARGO_TARGET_DIR` is never auto-bound into the sandbox

- **WHEN** `CARGO_TARGET_DIR` resolves to `~/.lotan/target`, `~/.shachar/target`, `~/.ssh`, `~`, or `/`
- **THEN** the OS sandbox does NOT add that path to its writable bind set

#### Scenario: Unset `CARGO_TARGET_DIR` leaves parallel builds lock-free

- **WHEN** `CARGO_TARGET_DIR` is unset in the parent environment and local `[worker.env]`
- **THEN** `worker.Run` does not inject `CARGO_TARGET_DIR` and each worker builds in its own worktree

## ADDED Requirements

### Requirement: Recursive stripping of gitignored worktree build artifacts

When `[worktree] strip_artifacts_enabled` is true, Lotan SHALL recursively strip nested directories matching `[worktree] artifact_dirs` from non-active linked worktrees (parked, dead-worker, or grace-period). Stripping SHALL never touch the primary checkout, active unparked runs, in-use process cwds, or symlinks, and SHALL delete a matched directory only after verifying both `git check-ignore -q -- ./<rel>` (exit `0`) and empty `git ls-files -z -- ./<rel>`.

#### Scenario: Nested gitignored Rust and Node build directories are stripped from an idle worktree

- **WHEN** a parked or grace-period linked worktree contains gitignored `rust/target/` and `internal/hubui/web/node_modules/` with no tracked files inside them
- **THEN** artifact stripping removes both nested directories and leaves all tracked and untracked source files intact

#### Scenario: Tracked or non-ignored files inside a matching directory name are preserved

- **WHEN** an idle worktree contains a directory named `build/` that is not gitignored, or a gitignored `dist/` directory containing a force-added tracked file `dist/keep.txt`
- **THEN** artifact stripping skips the directory and leaves every tracked and non-ignored file untouched

#### Scenario: Symlinked artifact directory is never followed or deleted outside the worktree

- **WHEN** an idle worktree contains a symlink named `target` pointing to a directory outside the worktree
- **THEN** artifact stripping skips the symlink and leaves the external target directory untouched
