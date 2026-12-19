# shachar/worker Specification Delta

## MODIFIED Requirements

### Requirement: Worker environment scrubbing
`worker.Run` SHALL scrub inherited env per `[worker.env_policy]` (`mode = "scrub"` baseline + `allow` minus `deny`; `mode = "inherit"` minus `deny`). Local `[worker.env]` keys SHALL NOT match `env_policy.deny` (refused at `config.Load`), and provider `harnessEnv` SHALL apply after `[worker.env]` so provider bindings cannot be silently clobbered. Host execution of a local `[release] mode = "command"` probe SHALL likewise scrub inherited env per `[worker.env_policy]` before adding `SHACHAR_*` probe vars.

#### Scenario: Sensitive ambient credentials are stripped by default
- **WHEN** the parent environment contains `AWS_SECRET_ACCESS_KEY`, `VAULT_TOKEN`, `SSH_AUTH_SOCK`, and `HTTPS_PROXY` and `[worker.env_policy]` uses default `mode = "scrub"`
- **THEN** the spawned worker receives `HTTPS_PROXY` and does NOT receive `AWS_SECRET_ACCESS_KEY`, `VAULT_TOKEN`, or `SSH_AUTH_SOCK`

#### Scenario: Explicit deny overrides allow
- **WHEN** `allow = ["AWS_*"]` and `deny = ["AWS_SECRET_ACCESS_KEY"]`
- **THEN** `AWS_REGION` reaches the worker while `AWS_SECRET_ACCESS_KEY` is stripped

#### Scenario: Provider `harnessEnv` wins over colliding local `[worker.env]`
- **WHEN** local `[worker.env]` sets `AWS_REGION = "us-west-2"` and the active provider binding in `~/.shachar/tiers.toml` sets `region = "eu-west-1"`
- **THEN** `workerExtraEnv` exports `AWS_REGION=eu-west-1` to the worker

#### Scenario: Local command-mode release probe runs with scrubbed environment
- **WHEN** `~/.shachar/repos/<key>/lifecycle.toml` (`0600`) configures `[release] mode = "command"` and `command = "probe"`, the host environment holds `AWS_SECRET_ACCESS_KEY=secret`, and `[worker.env_policy]` uses default `mode = "scrub"`
- **THEN** `epiccloseout` runs `sh -c probe` with the five `SHACHAR_*` variables and baseline scrubbed env, without `AWS_SECRET_ACCESS_KEY`

## ADDED Requirements

### Requirement: Local `worktree.copy_paths` enforces source containment inside the repository root
When copying local `[worktree] copy_paths` entries into a fresh worktree, `worktrees.Ensure` SHALL confine source reads to the resolved repository root (using kernel-enforced `os.OpenRoot`) in addition to enforcing target containment inside the worktree. Any leaf or intermediate source symlink resolving outside the repository root, or any dangling source symlink, SHALL fail closed with a configuration error and tear down the fresh worktree without copying host files.

#### Scenario: Escaping source symlink is refused without copying host file
- **WHEN** local `[worktree] copy_paths = [".env"]` and `<repoRoot>/.env` is a symlink to `/etc/hosts` (or `<repoRoot>/secrets` is a symlink to a directory outside `repoRoot`)
- **THEN** `worktrees.Ensure` fails closed with a configuration error naming the escaping source entry, copies nothing, and tears down the fresh worktree

#### Scenario: In-repo source symlink remains supported
- **WHEN** local `[worktree] copy_paths = ["link/.vault_pass"]` and `<repoRoot>/link` is a symlink to a directory inside `repoRoot`
- **THEN** `copyIn` copies the regular file normally and preserves existing ignore-guard enforcement
