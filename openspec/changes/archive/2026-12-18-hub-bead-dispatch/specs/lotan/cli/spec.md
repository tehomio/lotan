# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: `lotan-server token` administration subcommands and serve flags
`lotan-server` SHALL provide `lotan-server token mint --name <name> --repos <csv> [--role worker]`, `lotan-server token list`, and `lotan-server token revoke <name-or-id>` operating against the configured hub store (`--db-driver`, `--db-dsn`), printing a newly minted raw token once to stdout and never printing raw secrets on `list`. `lotan-server serve` SHALL accept `--db-driver`, `--db-dsn`, `--lease-ttl`, `--dispatch-interval`, `--strict-worker-auth`, `--auth-config`, `--repos-config`, and `--workspace-dir` (with matching `LOTAN_SERVER_*` environment defaults).

#### Scenario: `lotan-server token mint` stores only a hash and prints the secret once
- **WHEN** an operator runs `lotan-server token mint --name ci-mac --repos org/app` followed by `lotan-server token list`
- **THEN** `mint` outputs the raw bearer token once and exits `0`, and `list` displays `ci-mac` and its repo scope without outputting the raw token

### Requirement: Worker-mode `lotan loop --hub-mode` and `lotan drain` hub proxy
`lotan loop` SHALL accept `--hub-mode standalone|worker` overriding `[server] mode`, failing fast if `worker` mode is enabled without `[server] enabled = true` or without a `server`-shape tracker identity. When `[server] mode = "worker"` is active for a repository, `lotan drain add|remove|list|status|allow` SHALL operate against the hub's shared drain API rather than the local journal.

#### Scenario: Worker-mode `lotan loop` refuses local-only tracker or disabled server
- **WHEN** an operator runs `lotan loop --hub-mode worker` in a repository with `[server] enabled = false` or `[tracker] shape = "local"`
- **THEN** `lotan loop` exits non-zero before starting any tick with a clear diagnostic message
