# lotan/supervisor-server-actions Specification Delta

## ADDED Requirements

### Requirement: Pure-Go GitHub REST client and explicit forge activation in `lotan-server`

`lotan-server` SHALL serve pull-request and release-train API calls via a pure-Go GitHub REST client keyed by `owner/repo` without executing `gh` or cloning bare git mirrors. Forge credentials SHALL activate only via explicit `[forge]` config or `--forge-*` flags (GitHub App, `token_file`, or `token_env`). Invalid or conflicting config SHALL exit `2`; absent config SHALL answer `503`.

#### Scenario: GitHub App mode mints and caches a repo-scoped installation token without cloning mirrors

- **WHEN** `lotan-server serve` is configured with `[forge]` GitHub App credentials and a `repositories` allowlist and receives `GET /api/v1/repos/{repoId}/prs`
- **THEN** it reads `private_key_file` via symlink-friendly open, mints an installation token scoped to the normalized bare repository names, caches it until five minutes before expiry, and answers `200` without invoking `gh` or creating a bare mirror in `--workspace-dir`

#### Scenario: Absent forge configuration keeps PR and closeout routes disabled

- **WHEN** `lotan-server serve` starts without `[forge]` or `--forge-*` flags (even with `--supervisor-config` enabling `[vault]` or `[deploy]`)
- **THEN** `GET /api/v1/repos/{repoId}/prs`, `POST /api/v1/repos/{repoId}/prs/{number}/merge`, and `POST /api/v1/repos/{repoId}/prs/{number}/closeout` respond `503 unavailable`

#### Scenario: Conflicting or malformed forge configuration fails closed at startup

- **WHEN** `lotan-server serve` is given both `[forge]` in `--supervisor-config` and `--forge-token-file` (or mixes `app_id` with `token_file`)
- **THEN** `lotan-server` refuses to start and exits with code `2`

### Requirement: Server-side async PR closeout worker over detached mirror worktrees

When forge access is configured, `POST /api/v1/repos/{repoId}/prs/{number}/closeout` SHALL enqueue an async, per-`(repo, PR)` deduped worker over a detached hookless mirror worktree. It SHALL verify `pr.HeadSHA`, archive an active PR OpenSpec change Go-natively, merge `origin/<default>` without rebasing, and fast-forward push to `pr.HeadRef` without merging the PR. Outcomes SHALL be audited, and refusals or conflicts SHALL emit a `SupervisorWake`.

#### Scenario: PR closeout archives active change, merges default branch, and pushes without merging the PR

- **WHEN** an authorized caller posts `POST /api/v1/repos/{repoId}/prs/{number}/closeout` for an open PR carrying a synced active OpenSpec change behind `origin/main`
- **THEN** `lotan-server` answers `202 Accepted`, archives the change Go-native with hooks disabled, merges `origin/main`, fast-forward pushes to the PR head branch, records an `ok` `pr.closeout.run` audit row, and leaves the PR open for explicit merge

#### Scenario: Merge conflict or archive refusal aborts cleanly and wakes supervisors

- **WHEN** the async PR closeout worker encounters an unsynced delta spec or a merge conflict against `origin/main`
- **THEN** it aborts without pushing, records a `failed` `pr.closeout.run` audit row, and emits a `SupervisorWake` delivered live or replayed when a supervisor reconnects

### Requirement: Mirror HTTPS remote normalization and shell-free ephemeral git auth

`hubcloseout.Mirrors` SHALL normalize SSH and empty `git_remote_url` values to `https://<host>/<owner>/<repo>.git` using the repository's `owner/repo` and forge host. When forge auth is active, git commands SHALL receive origin-scoped Basic auth solely via `GIT_CONFIG_*` environment variables, with no shell, no `.git/config` credential writes, and all secrets scrubbed from errors and logs.

#### Scenario: SSH remote normalizes to HTTPS and authenticates without a shell or config write

- **WHEN** a repository registered with an SSH `git_remote_url` is fetched or pushed through `Mirrors` with an active forge token source
- **THEN** git targets the normalized HTTPS URL with `http.<origin>.extraHeader` passed only via `GIT_CONFIG_*` environment variables, `.git/config` contains no token, and any failing git error redacts the token and base64 credential
