# Proposal: Server Forge Access (`server-forge-access`)

## Problem

`lotan-server` exposes server-backed GitHub pull-request, release-train, and epic closeout workflows (`GET /api/v1/repos/{repoId}/prs`, `POST /api/v1/repos/{repoId}/prs/{number}/merge`, `POST /api/v1/repos/{repoId}/prs/{number}/closeout`, `GET /api/v1/repos/{repoId}/release-train`, `hubcloseout.Runner`, and `hubsupervisor.Host`), yet cannot execute them in production Kubernetes deployments for five concrete reasons:

1. **`gh` CLI dependency in a `FROM scratch` image:** `internal/hubcmd/supervisor_wire.go:137-143` wires `supervisorforge.NewGH` and `internal/hubcmd/hubcmd.go:303` wires `forge.NewGitHub`, both of which shell out to `gh`. Meanwhile `cmd/lotan-server/Dockerfile` is `FROM scratch` with no `git`, no `gh`, and no CA certificates, causing outbound HTTPS and mirror operations to fail at runtime.
2. **Unnecessary bare git clones on read/merge routes:** `hubserver.MirrorPullRequests` (`internal/hubserver/supervisor_actions.go:118-145`) and `hubsupervisor.MirrorForges` (`internal/hubsupervisor/adapters.go:380-405`) call `Mirrors.With(repo, ...)` to clone/fetch a bare git mirror just so `gh` has a working directory, adding latency, disk churn, and SSH failure modes even for pure API calls (`GET /prs`, `POST /prs/{n}/merge`, `GET /release-train`).
3. **Unwired PR closeout route:** `POST /api/v1/repos/{repoId}/prs/{number}/closeout` (`internal/hubserver/supervisor_actions.go:887-931`) is registered and gated, but `hubcmd.go` never wires `hubserver.Options.Closeout`, so the route permanently answers `503 unavailable`.
4. **No explicit server-side forge credentials or GitHub App support:** `lotan-server` has no `[forge]` section in `--supervisor-config` and no `--forge-*` flags, relying implicitly on ambient `GH_TOKEN`/`GITHUB_TOKEN` while unconditionally enabling `PullRequests` whenever any `--supervisor-config` is supplied (`internal/hubcmd/hubcmd.go:268-271`). It cannot mint short-lived, repository-scoped GitHub App installation tokens or pick up rotated Kubernetes Secrets.
5. **SSH-only remotes and shell-dependent git auth:** `hub_repos.git_remote_url` commonly stores SSH remotes (`git@github.com:org/repo.git`) or is empty. `hubcloseout.Mirrors` (`internal/hubcloseout/mirror.go:84-112`) fails on empty remotes, cannot authenticate SSH inside a keyless distroless container, and has no shell-free HTTPS token injection.

## Scope

### In scope
- **Pure-Go GitHub REST client & credential provider (`internal/hubforge`):** Zero new `go.mod` dependencies; stdlib + `internal/netutil`. Supports GitHub App (RS256 JWT + cached installation token with optional `repositories` allowlist), `token_file` (re-read per call via symlink-friendly `os.Open`), and `token_env`. Backs `hubserver.PullRequests` (bypassing bare mirror clones on `GET /prs`, `POST /prs/{n}/merge`, and `GET /release-train`), `supervisorforge.Client`, and `hubcloseout.Runner`'s `forge.Forge` so `lotan-server` never executes `gh`.
- **Explicit forge configuration & opt-in activation (`internal/hubcmd`):** Add `[forge]` table in `--supervisor-config` and standalone `--forge-*` / `LOTAN_SERVER_FORGE_*` flags on `lotan-server serve` with fail-closed conflict/validation rules (exit 2 on invalid config). Without forge config, `/prs`, `/prs/{n}/merge`, and `/prs/{n}/closeout` return `503`.
- **Mirror HTTPS remote normalization & shell-free git auth (`internal/hubcloseout`):** Auto-normalize SSH or empty `git_remote_url` to `https://<host>/<owner>/<repo>.git` and inject per-command origin-scoped Basic auth via `GIT_CONFIG_COUNT`/`KEY_0`/`VALUE_0` (no shell, never written to `.git/config`, scrubbed from errors/logs).
- **Async server-side PR closeout worker (`internal/hubcloseout`, `internal/hubsupervisor`, `internal/hubserver`):** Wire `CloseoutTrigger` (`POST /api/v1/repos/{repoId}/prs/{number}/closeout`) as an async, per-`(repo, PR)` deduped worker over `Mirrors.WithWorktree` running Go-native `openspecarchive.Archive` (when an active change is present) + `git merge --no-edit origin/<default>` + fast-forward push; emit supervisor wakes (with reconnect replay) and durable `hub_action_audit` rows on outcomes and failures; leave final PR merge to `supervisor pr merge` after CI passes.
- **Distroless container image, Renovate & CI smoke gate (`cmd/lotan-server/Dockerfile`, `.config/mise/scripts/lotan-server-image.sh`, `renovate.json`, `.github/workflows/ci.yml`):** Switch to digest-pinned `cgr.dev/chainguard/git` (non-root `65532:65532`, read-only rootfs, `git` + `ca-certificates`, no `gh`, no shell), ensure `--workspace-dir` and `git` work cleanly with empty/`/` `HOME` and writable `emptyDir` mounts, enable Renovate's `dockerfile` manager, and add a CI image build + read-only smoke test.
- **Tier-1 integration test & docs (`internal/itest/seam_hub_test.go`, `internal/itaudit/manifests.go`, `docs/scheduler-web.md`, `ARCHITECTURE.md`):** Add `IT-HUB-07` exercising the real `lotan-server` binary with zero `gh` on `PATH`, update the coverage manifest, and update operator/architecture docs.

### Out of scope
- Non-GitHub forges (GitLab, Bitbucket) in `internal/hubforge`.
- Changing `lotan` standalone/worker CLI's local `gh`-based `internal/forge` / `internal/github` / `internal/supervisorforge` adapters.
- Adding merge capability to `internal/scheduler` or `internal/forge.Forge` (`NO MERGE BY DESIGN` remains enforced).
- Automating PR merge inside `POST /prs/{n}/closeout` (final merge remains explicit via `supervisor pr merge` after CI passes).
- Hub database schema migrations (no new tables required; outcomes persist in existing `hub_action_audit` and wakes route through `SupervisorConnect` + `hubsupervisor.Host` replay buffer).
- Downstream `tevel` Helm chart / Vault / ExternalSecret manifests (tracked in `tevel` against the coordination contract in `design.md`).

## Settled decisions

1. **Forge transport**: Pure-Go GitHub HTTP client keyed by `owner/repo` for `lotan-server` (zero new `go.mod` dependencies; uses stdlib + `internal/netutil`; no `gh` in image; bypasses bare git clones on `GET /prs`, `POST /prs/{n}/merge`, and `GET /release-train`; also backs `hubcloseout.Runner`'s `forge.Forge` so the container never executes `gh`). Must preserve `internal/supervisorforge/pat_guard_test.go` (never mention `statusCheckRollup` in non-comment Go code), `internal/supervisorforge/boundary_test.go` (`internal/scheduler` never imports `internal/supervisorforge`), and `internal/forge` `NO MERGE BY DESIGN`.
2. **Container image**: Digest-pinned `cgr.dev/chainguard/git` (distroless, non-root `65532:65532`, read-only rootfs, `ca-certificates` + `git`, no `gh`, no shell), writable `emptyDir` contract for `--workspace-dir` and `/tmp` (also ensure `--workspace-dir` does not fail if `HOME` is unset or `/` when explicitly set, and handle `HOME` cleanly for `git` / `os.UserHomeDir()`). Enable `dockerfile` manager in `renovate.json`, and add a CI container build + smoke check in `.github/workflows/ci.yml`.
3. **`POST /api/v1/repos/{repoId}/prs/{number}/closeout`**: In scope — wire `CloseoutTrigger` as an async, per-repo+PR deduped worker over `Mirrors.WithWorktree` running Go-native `openspecarchive.Archive` (if an active OpenSpec change is present on the PR branch) + `git merge --no-edit origin/<default>` + fast-forward push to `pr.HeadRef`; surface conflicts/archive refusals/push errors as supervisor wakes + audit events; leave final PR merge to `supervisor pr merge` once CI passes.
4. **Credentials & activation**: `[forge]` table in `--supervisor-config` supporting three mutually-exclusive modes:
   - GitHub App: `app_id`, `installation_id`, `private_key_file`, optional `repositories` allowlist (e.g. `["lotan", "tevel", "zaphon"]` or `owner/repo`), optional `api_url` / `host` / `ca_cert` / `ca_path` / `timeout`; pure-Go RS256 JWT + short-lived installation token cached until ~5m before expiry, re-reading `private_key_file` on every mint via symlink-friendly `os.Open` (for k8s Secret rotation).
   - Token file: `token_file` re-read on every call via symlink-friendly `os.Open`.
   - Token env: `token_env` (e.g. `GH_TOKEN` / `GITHUB_TOKEN`).
   - Plus standalone CLI/env flags on `lotan-server serve` (`--forge-*` / `LOTAN_SERVER_FORGE_*`).
   - Explicit opt-in activation: without forge config, `GET /prs`, `POST /prs/{n}/merge`, and `POST /prs/{n}/closeout` stay `503`. Invalid forge config fails startup with exit 2.
5. **Mirror HTTPS URLs & auth**: Auto-normalize SSH (`git@<host>:<owner>/<repo>.git`, `ssh://...`) or empty `git_remote_url` (using `repo.RepoName` + forge host) to `https://<host>/<owner>/<repo>.git`, and inject per-command forge token auth via `GIT_CONFIG_COUNT` / `GIT_CONFIG_KEY_0` / `GIT_CONFIG_VALUE_0` (`http.<origin>.extraHeader=Authorization: Basic ...`) — no shell required (distroless-compatible), never written to `.git/config`, and scrubbed from error outputs/logs.

## Blast-radius & rollback summary

- **Blast radius:**
  - `lotan-server` binary & container image: Replaces `FROM scratch` with digest-pinned `cgr.dev/chainguard/git`; adds pure-Go forge transport, `[forge]` config / `--forge-*` flags, and async `PRCloseoutWorker`. Zero protobuf, `hubstore` schema, or worker-loop wire changes.
  - Behavioral change for existing `--supervisor-config` operators without `[forge]`: `GET /prs` and `POST /prs/{n}/merge` now fail closed with `503 unavailable` until `[forge]` or `--forge-*` is explicitly configured (previously `--supervisor-config` implicitly wired `gh` over ambient env).
  - Downstream `tevel` cluster deployment: Requires writable `emptyDir` mounts for `--workspace-dir` and `/tmp`, TCP `443` egress to GitHub, and a mounted GitHub App PEM key Secret + `[forge]` config block.
- **Rollout sequence (expand-then-contract):**
  1. Ship `lotan-server` release with pure-Go forge client, `cgr.dev/chainguard/git` image, and opt-in `[forge]` activation.
  2. Update `tevel` Helm chart image tag, add writable `emptyDir` volumes and GitHub TCP `443` egress NetworkPolicy (forge remains off; existing endpoints stay healthy).
  3. Provision GitHub App PEM Secret in Vault/ExternalSecret and add `[forge]` to `--supervisor-config`; verify `/prs`, `/release-train`, `/closeout`, and `/merge`.
- **Reversibility & rollback:**
  - Zero DB migrations; removing `[forge]` (or rolling back the `lotan-server` image tag) instantaneously restores pre-change behavior with no schema or data rollback.
  - GitHub App installation tokens are short-lived (1h) and revocable at GitHub without touching `lotan-server` state; pushed closeout commits are non-forced fast-forwards on PR branches only (never default branches).

## Affected Public Surfaces

- `lotan/supervisor-server-actions` — pure-Go GitHub REST client, `[forge]` / `--forge-*` opt-in activation, async PR closeout worker, and mirror HTTPS normalization with ephemeral git auth.
- `lotan/forge` — pure-Go server forge preserving `NO MERGE BY DESIGN` in `internal/forge`, `internal/scheduler` isolation, and PAT-safe CI reads without `statusCheckRollup`.
- `lotan/web` — digest-pinned distroless `cgr.dev/chainguard/git` container image, read-only rootfs / `emptyDir` / `HOME` contract, and CI container smoke verification.
