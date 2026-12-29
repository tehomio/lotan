# Testing Gotchas

- Run `mise run go:generate` before bare `go test` or `go build` in a fresh
  checkout (`payload.tar.gz`, `internal/hubpb/*.pb.go`, and `internal/hubui/dist`
  are generated and gitignored).
- `mise run go:test` passes `-count=1` because guard tests read repo-root
  runtime inputs (such as `docs/scheduler.md`) outside Go's package cache.
- Inside a scheduler pane, `mise run harness-telemetry:test` fails three
  `reviewer-routing` tests: the inherited `LOTAN_JOURNAL` and
  `LOTAN_SPAWN` change pane-provider detection. Run it under
  `env -u LOTAN_JOURNAL -u LOTAN_SPAWN`.
- Keep test fakes in `fake*.go` files referenced only by `_test.go`.
- Start test servers (`vault server -dev`, Postgres, ...) only with a temporary `HOME`; start `vault` only with `-dev-no-store-token`; never touch `~/.vault-token`.
- A fresh test `HOME` resolves the private root to `~/.lotan`. Place home
  fixtures via `layout.PrivateRoot` or `config.ServerConfigPath(home)`, not a
  literal `~/.lotan`, or a layout-created `~/.lotan` silently hides them.
- `tmux list-panes` fixtures for `internal/tmux` carry 12 fields: the
  `@lotan_fresh`/`@lotan_title` pair, then the legacy
  `@shachar_fresh`/`@shachar_title` pair, then `pane_title` last.
- A new hub HTTP route, hub RPC, top-level CLI command, built-in supervisor
  plugin or top-level `Config` key fails `go test ./internal/itaudit` (and
  `go run ./internal/itaudit -repo-root .`) until it has an entry in
  `internal/itaudit/manifests.go`; removing one fails until its stale entry
  goes too.
- `lotan-server` reads and claims shared-tracker beads through
  `internal/doltbeads` (MySQL wire), never `bd`, so the bd shim cannot feed
  hub dispatch or the hub drain API. Hub scenarios use the loopback
  `DoltServer` in `internal/itest/seam_hub_dolt_test.go`; it answers only
  doltbeads' SQL, so new doltbeads SQL needs a matching case there.
- A loop's hub client pushes `RepoState` when its session starts, then only
  every 10s (`hubclient.DefaultRefreshInterval`). To see a journal change on
  the hub quickly, a scenario creates it before the loop connects (see
  `startHubConductor`). Live reads such as `pane-digests` relay at once.
- Tier-2 live journeys (`internal/itest/live`): `bwrap` mounts an empty tmpfs
  over `/tmp`, so a binary the sandboxed agent or lotan's proxy bridge must
  exec has to live outside it (`TestMain` builds into the user cache dir).
  `lotan-server` dials Dolt as `LOTAN_SERVER_DOLT_USER` (empty by default), and
  a stock `dolt sql-server` accepts only `root`. The `time.Sleep` ban covers
  that directory too, so its `WaitFor` polls with `time.After`.
- A supervisor runner with a live harness triages every new question with the
  LLM before opening its prompt pane (`question_triage.go`). A test that pins
  pane mechanics rather than triage sets `PromptConfig.TriageTimeout: -1`.
- The runner's 15s reconcile ticker races driver events in one `select`, so
  `rig.sync()` is no barrier for a tick. Give the runner a fake question
  source and wait for its call count (`triageRig.tick` in
  `internal/supervisorrun/runner_test.go`) before asserting a tick's effect.
- Pass `lotan skill eval prepare ... --out` an absolute directory outside the
  repo (e.g. `/tmp/<name>`): the default relative `.lotan/eval-runs/...` plan
  makes every code grader resolve its script under the trial work dir, so all
  graders fail with "can't open file" and the score is meaningless.
- A skill-eval code-grader argument that contains `/` and does not start
  with `-` is a package path: prepare refuses it unless it exists in the skill
  package, and the runner rewrites it to the snapshot. Pass a work-directory
  path as `--flag=evals/fixtures/x/repo/FILE`, never as a separate argument.
- A Build pane exports `LOTAN_REPO` (the primary checkout) and `LOTAN_STATE_DIR`.
  An ad-hoc `lotan init`, `activate` or `update` probe run from a scratch dir
  inherits them and writes into the primary checkout, not the scratch repo.
  Probe with `env -i PATH=/usr/bin:/bin HOME=<scratch> lotan ...` (the itest
  `Env` already drops every `LOTAN_*` variable).
- The Dolt double also answers `doltbeads.Create` (issue prefix `app`, ids
  `app-<4>`), `caused-by` edges and `metadata`: `DoltServer.Issues` and
  `Issue(...).CausedBy` / `.Metadata` let a hub scenario assert filed beads.
- The governed hub action routes (`clear-exhausted`, `kill-pane`,
  `drain-add`, `lease abort`) answer `503` without `Options.Store`, and
  `clear-exhausted`/`kill-pane` spend a 1-per-run rolling 24h budget, so a
  test relaying them passes a store (`openTestStore`) and uses a fresh run id
  (or an admin `override: true`) for every successful call it repeats.
- A thin supervisor's triage timeout fails open only on the fixed 15s
  `PromptReconcileInterval` tick, past the 15s Tier-1 scenario budget, so
  `IT-SUP-14` fails a `triaging` escalation open through a harness crash (the
  agy shim's `CrashOn`) and leaves the timeout path to `runner_test.go`. For
  the same reason (plus the 10s `RepoState` refresh) a headless question
  escalation's auto-resolve on answer is unit-tested only.
- Run `lotan spec check` from a worktree as `LOTAN_REPO=$PWD lotan --repo . spec
  check ...`, or as `go run ./cmd/lotan spec check` (what CI runs): an exported
  `LOTAN_REPO` naming the main checkout masks the worktree's `[spec_tests]`, and
  an installed binary older than the canonical-only `all` mode also counts
  unarchived `openspec/changes/*` deltas. `coverage_mode = "all"` is on, so a
  new canonical requirement fails CI until it has a `@spec-ref:` or an
  allowlisted waiver (see `docs/testing.md`).
- `evalcore.PiRunner` sandboxes every trial fail-closed (`bwrap`/`sandbox-exec`).
  A unit test driving a fake `pi` sets `UnsafeNoSandbox: true` (the fake re-execs
  the test binary, which the sandbox does not mount); sandbox wiring is tested
  with the pass-through `fakeSandbox` in `internal/evalcore/fakesandbox_test.go`.
  `bwrap` cannot mount onto a symlink (`/etc/resolv.conf` under
  systemd-resolved), so the policy binds such `/etc` targets at their own path.
- A `lotan-server` stopped mid controller pass keeps the release step's row
  lock (`hubstore.DefaultReleaseStepLockTTL`, 2m on the release control
  clock): its unlock runs on a cancelled context. A scenario that restarts the
  seam server during a release run (`IT-HUB-21`) steps the seam clock past the
  TTL after the restart, or the restarted controller skips the step until then.
  Also, `fakeGitHub.mount` serves an extra `http.ServeMux` through the mux's
  own `ServeHTTP`: the handler `ServeMux.Handler` returns sees no path values.
- A hub-following host (`[update] follow = "hub"`) needs a release-stamped
  binary: `update.WatchEligible` refuses `dev`, and `update.ParseVersion`
  allows no `-` inside a prerelease (`0.0.1-itest`, not `0.0.1-itest-release`),
  or the loop silently prints `hub follow off`. A follower swaps the binary it
  runs, so a scenario copies `bins.SeamLotan` to a private path and runs that.
  On the production 15s `update.FollowInterval` a drain-and-update takes two
  steps; the seam lotan's `LOTAN_SEAM_FOLLOW_INTERVAL` makes it fit a scenario.
  A restarted seam server keeps its address only when started with `--listen`
  of the old one (`rcWorld.start` does), so a connected worker finds it again.
- A release-controlled Release Please PR that is green and qualified before
  the run's release step is in flight is seen by the release PR manager as an
  ordinary PR first: under `release_pr_merge = "human"` it raises a
  `release-pr-merge` card, which it withdraws once the plan takes the PR over.
  `IT-HUB-12`'s release control leg keeps the PR's checks pending until the
  run releases, so the hub never sees it ready outside the run.
- A missing `hubcloseout.Mirrors` mirror is cloned in the background. A
  closeout `Runner.Tick` or a supervisor `Host` periodic run (both under
  `hubcloseout.NoCloneWait`) skips the repository with `ErrMirrorNotReady`
  until the clone is done, so a test that expects the first tick to act warms
  the mirror first with a waiting `Mirrors.With` (see `warmMirrors` in
  `internal/hubcloseout/runner_test.go`). A git fake must create the clone
  target (`argv[len-1]`), because the mirror is renamed into place from it.
- A user overlay layer's `overlay.toml` (`~/.lotan/overlay/` or
  `.../repos/<key>/`) must be a private `0600` file: `overlay.LoadLayered`
  checks the opened descriptor (`fspath.CheckPrivateFile`) and
  `lifecycleconfig` opens it with `fspath.OpenPrivateRegular`, so a fixture
  written `0644` fails with "mode 0644 is not 0600" before the manifest is
  parsed. The shared fixture writers (`writeStatusTiersFile`, `writeTree`,
  `writeRel`) write it `0600`.
- Reproducing a CLI bug by hand from a scheduler pane: clear the `LOTAN_*`
  environment (`env -i PATH="$PATH" HOME=<tmp> lotan ...`). A pane exports
  `LOTAN_REPO` naming the main checkout, so a bare `lotan init` there runs in
  source scope against that checkout even with a temporary `HOME`.
- Tier A golden replays (`lotan release golden run --tier deterministic`) run
  with a scrubbed environment: a scratch `HOME`, no `MISE_*`, only `PATH` and a
  few others kept. A mise shim on `PATH` (CI's mise-action) then fails with
  "Config files in .../mise.toml are not trusted"; the RC sandbox puts
  `mise bin-paths` first on `PATH` for the replay. A replay must not call
  `mise` itself.
- The live RC smoke's release-plan journey needs the server's trusted
  `[release_pipeline]` enabled (`--supervisor-config`, plus a server forge);
  without it `POST .../release-plans` answers 409 `release-pipeline-disabled`.
- The `go-integration` Tier-1 wall-clock gate's runner-speed normalization is
  **not proven**: on PR #866 (4 vCPU, all tests green), AWS `m8id.xlarge` ran
  54–56s raw (5 runs) while Azure `"Virtual Machine"` ran 66–108s raw in at
  least two sub-classes; the fsync-SQLite probe (`5086f5ec`, run 51725281645)
  varied 154–487ms on Azure and normalized Azure to 33–52s vs AWS 51s; the
  current non-fsync probe (`22cef899`: `nproc` workers × `200` `git --version`,
  `3000` non-fsync file ops, `8000` SQLite WAL ops with `synchronous=OFF`,
  provisional `ref_ms=500`) has one run so far (51733628795: Azure 103s, probe
  1011ms, clamped x2.00, normalized 51s) and back-computes to only ±10–14%.
  The 75s normalized ceiling therefore stays warn-only, the 150s raw hard stop
  is the only failing limit, and the hub's change-point detector catches real
  slowdowns; proof and any return to a failing ceiling are tracked in
  `lotan-904fs`. Retrying on the same slow runner repeats the same slowness
  (lotan-drz2g, lotan-7ns3e, lotan-lnyvm). The `Cloud:` line of "Set up job"
  and `Tier-1 runner identity:` in the gate step name the runner's host.
- A Tier-1 pane on `[worker] harnesses` with `agy` runs a real ACP worker
  (`lotan worker --harness agy`) against the `agy` shim: it claims every
  `steer-*.json` within ~200ms and exits (removing `worker-acp.json`) as soon
  as a turn ends with no steer pending. Assert delivery through the shim's
  `Commands` or `worker-stream.jsonl` `steer` records, never by claiming the
  files yourself, and set `AgyState.HoldOn` (`"*"` for every prompt) when the
  worker must stay live for later legs.
