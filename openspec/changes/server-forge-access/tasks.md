# Tasks: Server Forge Access (`server-forge-access`)

Parallel waves are strictly file-disjoint. Every package passes `mise run go:test` (and its relevant linters) with only its `depends_on` merged.

```yaml
packages:
  # ---- Wave 1: Foundations (all 4 parallel, strictly file-disjoint) ----
  - id: hubforge-auth-and-client
    title: Implement pure-Go internal/hubforge GitHub REST client and App/file/env token sources
    owner: mid-engineer
    depends_on: []
    files:
      - internal/hubforge/doc.go
      - internal/hubforge/auth.go
      - internal/hubforge/auth_test.go
      - internal/hubforge/client.go
      - internal/hubforge/client_test.go
      - internal/hubforge/boundary_test.go
    spec: |
      Create package internal/hubforge using only Go stdlib + internal/netutil (zero go.mod changes):
      - TokenSource interface (`Token(ctx context.Context) (string, error)`) with 3 modes:
        1. AppTokenSource: reads private_key_file via symlink-friendly os.Open on every mint (64 KiB cap; accepts PKCS#1 RSA PRIVATE KEY and PKCS#8 PRIVATE KEY; refuses non-RSA or <2048-bit), signs RS256 JWT (iat=now-60s, exp=now+540s, iss=app_id), calls POST /app/installations/{installation_id}/access_tokens with normalized bare repository names in {"repositories":[...]} when allowlist is set, caches token under sync.Mutex until 5m before expires_at, supports Invalidate(staleToken) for single 401 retry.
        2. FileTokenSource: reads token_file via symlink-friendly os.Open on every call (4 KiB cap, trimmed).
        3. EnvTokenSource: reads os.LookupEnv(tokenEnv) on every call.
      - Config & New(cfg Config) (*Client, error): validates mutually-exclusive mode, host (default "github.com"), api_url (default https://api.github.com or https://<host>/api/v3; config.IsSafeEndpointURL), ca_cert/ca_path (netutil.RootCAs/CAPathFiles), positive timeout (default 30s), repositories allowlist normalization ("repo" or "owner/repo"). Does no network or key-file I/O in New.
      - Client over netutil.NewHTTPClient(timeout, true, extraCAFiles...): ResolveOwnerRepo(hubstore.Repo) with slug validation, client-side repositories allowlist check (ErrRepoNotAllowed), token/PEM/control-char error scrubbing.
      - REST endpoints (NEVER mention statusCheckRollup in non-test Go code!):
        - ListOpenPRs (pulls list paginated to 200 + per-PR detail for mergeable/mergeable_state + Actions runs GET .../actions/runs?head_sha= + combined status GET .../commits/{sha}/status, folded pessimistically).
        - MergePR (PUT .../pulls/{n}/merge with sha and merge_method; never deletes branch).
        - PRFiles, EditPRTitle, EditPRBody, ClosePR, ReopenPR, ViewRelease, DownloadReleaseAsset (dedicated redirect client stripping Authorization on cross-host/scheme redirects, safe basename, O_CREATE|O_EXCL).
        - forge.Forge methods: Name, PullRequestForBranch, Refresh, CreatePullRequest, MarkReady, ApplyReviewMetadata, ListReviewFeedback, ReplyToReviewComment, CIState, WorkflowRunsForSHA, PullRequestsForBase.
      - Exported adapters: Client.Token(ctx), Client.Host(), Client.PullRequests() (*PullRequestsAdapter structurally satisfying hubserver.PullRequests and applying hubcloseout.CheckMerge before HTTP), Client.SupervisorClient(repo) (supervisorforge.Client, error), Client.ForgeFor(repo) (forge.Forge, error).
      - boundary_test.go: verify internal/scheduler never imports internal/hubforge.
    acceptance_tests: |
      Unit tests in auth_test.go, client_test.go, and boundary_test.go pass under `mise run go:test` and `mise run go:lint`; `internal/supervisorforge/pat_guard_test.go` and `boundary_test.go` pass.

  - id: hubcloseout-mirror-https-auth
    title: Add mirror HTTPS URL normalization and shell-free ephemeral GIT_CONFIG auth
    owner: mid-engineer
    depends_on: []
    files:
      - internal/hubcloseout/mirror.go
      - internal/hubcloseout/mirror_test.go
    spec: |
      Update internal/hubcloseout/mirror.go:
      - Add NormalizeMirrorRemoteURL(repo hubstore.Repo, defaultHost string) (string, error): keeps local paths, file://, clean https:// and loopback http://; rewrites SCP SSH (git@<host>:<owner>/<repo>[.git]) and ssh:// URLs to https://<host>/<owner>/<repo>.git; synthesizes https://<defaultHost>/<owner>/<repo>.git when GitRemoteURL is empty and RepoName/HubRepoID is owner/repo; refuses control chars, leading '-', or embedded URL userinfo.
      - Extend Mirrors with ForgeHost string, TokenFunc func(ctx context.Context) (string, error), CACert string, CAPath string.
      - Add Mirrors.WithContext(ctx, repo, fn) (keep With delegating with context.Background()). Update WithWorktree (in mirror_test/archive.go if needed — WithWorktree calls WithContext if refactored here or keep With accepting normalized URL; note: archive.go is untouched here if WithWorktree calls With or we keep WithContext called by With).
      - In gitRunner: set GIT_CONFIG_NOSYSTEM=1, GIT_CONFIG_GLOBAL=/dev/null, fallback HOME=m.Dir when HOME is unset or "/", forward proxy env vars (HTTP_PROXY/HTTPS_PROXY/NO_PROXY + lowercase) and ambient SSL_CERT_FILE/SSL_CERT_DIR when not overridden by m.CACert/m.CAPath, and set GIT_SSL_CAINFO / GIT_SSL_CAPATH when configured. When TokenFunc returns a token for an https (or loopback http) origin, inject GIT_CONFIG_COUNT=1, GIT_CONFIG_KEY_0=http.<origin>.extraHeader, GIT_CONFIG_VALUE_0=Authorization: Basic <base64("x-access-token:"+tok)> without a shell, without argv, without writing .git/config, and without forwarding ambient GH_TOKEN/GITHUB_TOKEN.
      - Scrub exact token, base64 credential, Authorization headers, GitHub token patterns, and terminal escapes from every error returned by gitRunner.Run, preserving `*process.CommandFailed` (return a scrubbed `&process.CommandFailed{Result: ...}` so `Worktree.Merge` still detects conflicts via `errors.As`).
    acceptance_tests: |
      Unit tests in internal/hubcloseout/mirror_test.go verify URL normalization (SSH, ssh://, empty remote, local path, unsafe/userinfo refusals), GIT_CONFIG_* origin-scoped env injection, absence of credentials in .git/config and scrubbed errors, and git execution with HOME="" and HOME="/".

  - id: hubsupervisor-direct-forge-and-wake-replay
    title: Add DirectForges opener, Host.EmitWake, and OnSupervisorConnect replay hook
    owner: junior-engineer
    depends_on: []
    files:
      - internal/hubsupervisor/adapters.go
      - internal/hubsupervisor/host.go
      - internal/hubsupervisor/host_test.go
      - internal/hubserver/service.go
      - internal/hubserver/http.go
      - internal/hubserver/supervisor_relay.go
      - internal/hubserver/supervisor_relay_test.go
    spec: |
      - internal/hubsupervisor/adapters.go: add DirectForges struct implementing ForgeOpener (resolves repo via Repos.GetRepo and calls Forge(repo) directly with repoRoot="", bypassing bare git mirror clones).
      - internal/hubsupervisor/host.go: add exported Host.EmitWake(ctx context.Context, e supervisorflows.WakeException) which normalizes e (preserving e.Flow or defaulting to "hub") and routes it through h.send(ctx, e) so undelivered wakes buffer in h.pending for Replay.
      - internal/hubserver/http.go, service.go, supervisor_relay.go: add optional OnSupervisorConnect func(ctx context.Context) to Options and ServiceOptions; invoke it asynchronously after attachSupervisor in SupervisorConnect so hubcmd can wire host.Replay when a supervisor reconnects.
    acceptance_tests: |
      Unit tests in internal/hubsupervisor/host_test.go and internal/hubserver/supervisor_relay_test.go verify DirectForges invokes the forge client without a mirror, EmitWake delivers live or buffers for Replay, and SupervisorConnect triggers OnSupervisorConnect.

  - id: container-image-renovate-ci
    title: Switch lotan-server Dockerfile to digest-pinned cgr.dev/chainguard/git with Renovate and CI smoke test
    owner: junior-engineer
    depends_on: []
    files:
      - cmd/lotan-server/Dockerfile
      - .config/mise/scripts/lotan-server-image.sh
      - renovate.json
      - .github/workflows/ci.yml
    spec: |
      - cmd/lotan-server/Dockerfile: replace FROM scratch with digest-pinned FROM cgr.dev/chainguard/git:latest@sha256:<current-digest>, keep COPY --chmod=0755 lotan-server /lotan-server, USER 65532:65532, EXPOSE 7420, ENTRYPOINT ["/lotan-server"], CMD ["serve"], and update header comments to reflect distroless git + ca-certificates, no gh/shell, read-only rootfs, and writable emptyDir mounts for --workspace-dir and /tmp.
      - .config/mise/scripts/lotan-server-image.sh: update any stale scratch comment while preserving all checksum, tag-validation, and digest-output behavior.
      - renovate.json: add "dockerfile" to enabledManagers and add a packageRules entry for cmd/lotan-server/Dockerfile (pinDigests: true, groupName: "container-base-images").
      - .github/workflows/ci.yml: add server-image job (and add it to the ci aggregator job's needs and check loop) that builds linux-amd64 lotan-server via `mise exec -- env CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o <ctx>/lotan-server ./cmd/lotan-server` (pinned Go 1.26), builds cmd/lotan-server/Dockerfile locally, asserts User == 65532:65532, verifies --version, git --version, absence of /bin/sh and gh, and starts `serve --insecure-no-auth --db-dsn /var/lib/lotan/workspaces/hub.sqlite --workspace-dir /var/lib/lotan/workspaces` under `--read-only --cap-drop=ALL --tmpfs /tmp:rw,noexec,nosuid,mode=1777 --tmpfs /var/lib/lotan/workspaces:rw,noexec,nosuid,mode=1777 -e HOME=` and verifies GET /healthz returns 200 ok.
    acceptance_tests: |
      `mise run repo:lint` (actionlint, shellcheck, yamllint) passes; local/CI container build + read-only smoke test passes.

  # ---- Wave 2: Async PR Closeout Worker ----
  - id: hubcloseout-pr-closeout-worker
    title: Implement async per-PR deduped PRCloseoutWorker over Mirrors.WithWorktree
    owner: mid-engineer
    depends_on:
      - hubcloseout-mirror-https-auth
      - hubsupervisor-direct-forge-and-wake-replay
    files:
      - internal/hubcloseout/archive.go
      - internal/hubcloseout/pr_closeout.go
      - internal/hubcloseout/pr_closeout_test.go
    spec: |
      - internal/hubcloseout/archive.go: update Mirrors.WithWorktree to use Mirrors.WithContext(ctx, repo, ...) so context cancellation propagates to TokenFunc and git commands.
      - internal/hubcloseout/pr_closeout.go: implement PRCloseoutWorker (NewPRCloseoutWorker(PRCloseoutOptions)) with TriggerCloseout(ctx, repo, pr) error (structurally satisfying hubserver.CloseoutTrigger) and Wait():
        - Per-(hubRepoID, pr.Number) inflight deduplication (returns nil idempotently if already running); rejects when BaseCtx is cancelled.
        - Runs async goroutine under BaseCtx with per-run Timeout (default 5m) tracked in sync.WaitGroup.
        - Refuses pr.HeadRef == defaultBranch(repo) (audit failed + wake, never mutates default branch).
        - Inside Mirrors.WithWorktree(runCtx, repo, "origin/"+pr.HeadRef, ...):
          1. Verify wt.Head() == pr.HeadSHA (on mismatch: audit failed "head-moved" + wake).
          2. Discover OpenSpec change deterministically: if epic/<id> and Beads returns record with closeout.OpenSpecChangeOf(rec), use that change if active in worktree; else inspect active openspec/changes/<name>/ dirs touched in origin/<default>..HEAD (0 -> skip, 1 -> archive, >1 -> refuse with "archive-ambiguous" wake + failed audit).
          3. If active change selected: call wt.Archive(runCtx, change, epicID). On *supervisorflows.ArchiveRefusal, emit WakeDeltaSpecUnsynced (or "archive-refused") wake + failed audit and return without push.
          4. If origin/<default> is not an ancestor of HEAD: call wt.Merge(runCtx, "origin/"+default). On conflict, emit WakeMergeConflict (with conflicting files) + failed audit and return without push.
          5. If HEAD moved: call wt.Push(runCtx, pr.HeadRef) (fast-forward only). On error, emit scrubbed "closeout-push-failed" wake + failed audit.
          6. On success: append durable hub_action_audit row (action "pr.closeout.run", outcome "ok", detail JSON with archivedChange, mergedBase, pushed, oldHead, newHead). Never merge the PR.
    acceptance_tests: |
      Temp bare upstream git repo tests in pr_closeout_test.go verify active OpenSpec archive + merge-sync + FF push, merge-sync-only when no change active, unsynced delta refusal, ambiguous change refusal, merge conflict abort + wake + audit, head-moved abort, default-branch refusal, per-(repo, PR) dedup, and clean shutdown Wait().

  # ---- Wave 3: Hub Server Config, CLI Flags & Wiring ----
  - id: hubcmd-forge-config-and-wiring
    title: Wire [forge] config, --forge-* flags, pure-Go forge adapters, and PRCloseoutWorker in lotan-server serve
    owner: mid-engineer
    depends_on:
      - hubforge-auth-and-client
      - hubcloseout-mirror-https-auth
      - hubsupervisor-direct-forge-and-wake-replay
      - hubcloseout-pr-closeout-worker
    files:
      - internal/hubcmd/flags.go
      - internal/hubcmd/flags_test.go
      - internal/hubcmd/supervisor_config.go
      - internal/hubcmd/supervisor_config_test.go
      - internal/hubcmd/supervisor_wire.go
      - internal/hubcmd/hubcmd.go
      - internal/hubcmd/hubcmd_test.go
    spec: |
      - internal/hubcmd/supervisor_config.go: add optional [forge] table (app_id, installation_id, private_key_file, repositories, token_file, token_env, host, api_url, ca_cert, ca_path, timeout) to supervisorConfigFile; validate strictly via hubforge.New (unknown keys and invalid/mixed modes refused). Expose Forge *hubforge.Client and ForgeConfig metadata on SupervisorConfig.
      - internal/hubcmd/flags.go: add --forge-app-id, --forge-installation-id, --forge-private-key-file, --forge-repositories, --forge-token-file, --forge-token-env, --forge-host, --forge-api-url, --forge-ca-cert, --forge-ca-path, --forge-timeout and matching LOTAN_SERVER_FORGE_* env vars to ServeFlags / ServeConfig.
      - internal/hubcmd/hubcmd.go & supervisor_wire.go:
        - Refuse startup (exit 2) when both --supervisor-config [forge] and any --forge-* / LOTAN_SERVER_FORGE_* setting are present.
        - Explicit opt-in activation: only when forgeClient != nil, configure Mirrors (ForgeHost, TokenFunc, CACert, CAPath), wire srvOpts.PullRequests = forgeClient.PullRequests() (no mirror clones), wire srvOpts.Closeout = prCloseoutWorker (drained on shutdown via Wait()), wire closeoutRunner Forge to forgeClient.ForgeFor(repo), and wire supervisorHost ServerForge via hubsupervisor.DirectForges.
        - When forgeClient == nil: leave srvOpts.PullRequests = nil and srvOpts.Closeout = nil (503 even when --supervisor-config has [vault]/[deploy]), and closeoutRunner's Forge callback returns an explicit unconfigured error without ever calling forge.NewGitHub / gh.
        - Wire srvOpts.OnSupervisorConnect to host.Replay when host != nil, and route PRCloseoutWorker.EmitWake through host.EmitWake (falling back to srv.SendSupervisorWake when host == nil); create `loops` before `srvOpts` and use late-bound closures where `srv`/`host` are initialized after `hubserver.New(srvOpts)`.
        - Update mirrorReleaseTags.LatestReleaseTag to call Mirrors.WithContext (supporting empty git_remote_url via NormalizeMirrorRemoteURL).
    acceptance_tests: |
      Unit tests in flags_test.go, supervisor_config_test.go, and hubcmd_test.go verify all 3 [forge] modes, invalid/conflicting config exit 2, explicit opt-in (503 without forge), live /prs + /merge + /closeout over loopback fake GitHub with zero gh calls, and clean startup with HOME="" and HOME="/" when --workspace-dir is explicit.

  # ---- Wave 4: Tier-1 Integration Test & Documentation (2 parallel, file-disjoint) ----
  - id: itest-hub-server-forge
    title: Add Tier-1 integration journey IT-HUB-07 for pure-Go server forge and update coverage manifest
    owner: mid-engineer
    depends_on:
      - hubcmd-forge-config-and-wiring
    files:
      - internal/itest/seam_hub_test.go
      - internal/itaudit/manifests.go
    spec: |
      - internal/itest/seam_hub_test.go: register IT-HUB-07 (Boundary: "hub", SpecRefs: ["openspec/specs/lotan/supervisor-server-actions/spec.md#Server-enforced approvals, holds, and untrusted-repo isolation", "openspec/specs/lotan/supervisor-server-actions/spec.md#Release-train capability gate and PR classification"], Invariant: "wiring:server-forge-pure-go-http").
        Start real compiled lotan-server with [forge] (generated RSA key + loopback fake GitHub REST server), SQLite hubstore, local bare upstream git repo with an active OpenSpec change and a failing pre-commit/post-checkout hook, and a poisoned gh shim on PATH that fails if ever executed:
        1. GET /api/v1/repos/{id}/prs returns 200 after App JWT -> installation token mint, with zero mirror clone created in --workspace-dir.
        2. POST /api/v1/repos/{id}/prs/{n}/closeout (before toggling patch-only mode, since handlePRCloseout enforces CheckMerge) returns 202 and WaitFor observes pr.closeout.run ok audit row + archived OpenSpec and merged main pushed to upstream bare repo (without executing repo hooks).
        3. POST /api/v1/repos/{id}/prs/{n}/merge refuses capability PR with 409 in patch-only mode (zero merge API call), then merges via REST PUT .../pulls/{n}/merge with sha after admin opens the capability window.
        4. Second lotan-server (using distinct db/token/workspace dirs or a second NewEnv(t)) without [forge] answers 503 on /prs, /merge, and /closeout.
      - internal/itaudit/manifests.go: map GET /api/v1/repos/{repoId}/prs, POST /api/v1/repos/{repoId}/prs/{number}/merge, and POST /api/v1/repos/{repoId}/prs/{number}/closeout to "it:IT-HUB-07".
    acceptance_tests: |
      `mise run go:test:it` and `mise run go:it:audit` pass within budget with zero `time.Sleep`.

  - id: docs-server-forge-and-arch
    title: Update docs/scheduler-web.md and ARCHITECTURE.md for pure-Go server forge and distroless git image
    owner: junior-engineer
    depends_on:
      - hubcmd-forge-config-and-wiring
      - container-image-renovate-ci
    files:
      - docs/scheduler-web.md
      - ARCHITECTURE.md
    spec: |
      - docs/scheduler-web.md: document [forge] in --supervisor-config (GitHub App, token_file, token_env, repositories allowlist, host, api_url, ca_cert, ca_path, timeout), standalone --forge-* / LOTAN_SERVER_FORGE_* flags and conflict refusal, explicit opt-in activation (503 without forge), async POST /api/v1/repos/{repoId}/prs/{number}/closeout behavior, and the digest-pinned cgr.dev/chainguard/git image + k3s read-only rootfs / emptyDir / TCP 443 egress contract (replacing stale FROM scratch and server gh prose).
      - ARCHITECTURE.md: add internal/hubforge to the Hub component map and trust boundaries, update the system context diagram/text so lotan-server talks HTTPS REST + git (never gh), and document mirror HTTPS normalization + ephemeral GIT_CONFIG_* auth + async PRCloseoutWorker while keeping internal/scheduler NO MERGE BY DESIGN.
    acceptance_tests: |
      `mise run go:context:lint` and `mise run repo:lint` pass.

consolidation_docs: []
requires_deploy: false
# Note: Cluster rollout (Helm chart, Vault/ESO Secret, NetworkPolicy) lives in tevel; see design.md §10.
```
