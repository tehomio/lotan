# Dispatch scheduler (`lotan`)

## What it is

A long-lived process that keeps a pool of agent panes working the beads on its
[drain list](./scheduler-drains.md) without a human driving each one. It runs in a zellij or herdr pane, or an hc terminal under herdr-core — its **home** —
and, on zellij, puts its workers in a sibling tab named after that home tab plus
`-slaves` (`Agentic` → `Agentic-slaves`). On herdr the home pane's workspace label
is the home-tab base and workers live in numbered sibling tabs
(`Agentic-slaves-1`, `-2`, …), at most `[multiplexer] panes_per_tab` per tab — see
[Multiplexer backends: herdr](scheduler-multiplexer-herdr.md). On herdr-core, the
third backend, each worker is an hc terminal; see
[Multiplexer backends: herdr-core](scheduler-multiplexer-herdr-core.md).
The backends are `internal/zellij`, `internal/herdr` and `internal/herdrcore`,
behind the backend-neutral contract in `internal/multiplexer`.

The scheduler is a *supervisor*, not an implementer. It claims beads, creates
worktrees, spawns agent sessions, watches pull requests, culls what is finished,
and starts the next thing. The actual engineering — and the merge, and closing
the bead — happens inside the panes.

A run's worktree is cut fresh from its base ref, so it inherits no gitignored
credentials. `[worktree] copy_paths` copies named files in (in this repository,
none today), and that is safe only because the repository
gitignores them: after the copy, `lotan` runs `git check-ignore` on each file
it landed and refuses the worktree if git would stage one. See
[Configuration](scheduler-configuration-zellij-1.md#configuration).

A repository has exactly one **fleet**. The **drain list** is its only source of
work, apart from a pending dashboard Research request a human requested for that
one bead: the fleet works the epics and beads an operator added with
`lotan drain add`. The one automatic entry is an accepted `planning-pr` Research
epic, enrolled on completion unless the requester opted out — see
[Drains](./scheduler-drains.md). `[selection] mode` unset resolves to `drains`;
`mode = "legacy"` and the retired selection and fleet keys are accepted, ignored
and warned (see [Turning drains mode on](./scheduler-drains.md#turning-drains-mode-on)).
The `auto` label is inert and `domain:*` labels are data. Which runs the fleet
may act on is a separate question, [run ownership](#run-ownership): it owns every
run on the board.

A fleet does not have to be a process anchored to a pane: **the conductor** can
serve it from a zellij session or a herdr workspace rather than a home pane — see
[The conductor](./scheduler-conductor.md). A fleet started the plain way
(`loop`, from a pane, no config) is one registration, won instantly.

- **Package:** root Go module (`github.com/tehomio/lotan`, CLI `lotan`), installed from a GitHub
  release — see [Installing and checking the asset suite](#installing-and-checking-the-asset-suite).
- **Agent-facing runbook:** [`.lotan/skills/lotan-scheduler.md`](../.lotan/skills/lotan-scheduler.md)
- **Specification realm:** [`openspec/specs/lotan/`](../openspec/specs/lotan/README.md) — the lotan domain registry and specs; see the [lotan realm spec rule](agent-tooling.md#lotan-realm-spec-rule) for when a change needs one.
- **Command/flag reference:** [`.agents/docs/reference/scheduler-cli.md`](../.agents/docs/reference/scheduler-cli.md)
  — every subcommand, and what is safe to run against a running `loop`
- **Tracker commits:** `lotan` owns when the tracker commits. A workflow's claim, hand-off and
  final sync go through `lotan tracker commit` (synchronous, so a hand-started run needs no
  loop), and the loop adds an `interval` commit on `[tracker] commit_interval_seconds`
  (default 300) — see the [`[tracker]` configuration](./scheduler-configuration-zellij-1.md#tracker),
  [`.agents/docs/reference/scheduler-cli.md`](../.agents/docs/reference/scheduler-cli.md) (tracker
  subcommand) and the AGENTS.md "Picking up a bead" section. On bd v1.2.2 in server mode bd still
  commits each of its own writes; lotan issues only the commits its points call for.
- **Committed policy:** [`.agents/scheduler.toml`](../.agents/scheduler.toml)
- **Local state:** the home layout under `~/.lotan/repos/<repo key>/` (`lotan config --paths` prints the exact `local_config` and `effective_state_dir`); see [Configuration](./scheduler-configuration-zellij-1.md#configuration)
- **Tasks:** `mise run sched:loop`, `sched:tick`, `sched:status`, `sched:compact`
  run the installed `lotan` binary; lotan's own suite is `go:test` / `go:lint`, and
  `go:skills:lint` and `go:personas:lint` run `lotan skill|persona audit` and `test` over the owned skill and persona corpora.

Finished epics with an active OpenSpec change are held when unstamped or stamped `merged-pr`; recognized `commit`, `draft-pr` and `ready-pr` gates have no consolidation child and skip the archive hold. Invalid or unknown stamps fail closed with a tick diagnostic. See [the detailed lifecycle policy](./scheduler-lifecycle-selection.md#finished-epics-are-closed).

**`loop` is the entrypoint.** A fleet that advances only when someone types at
it is not a fleet, so the supervising agent's first act is to start
`lotan loop` as a long-running process and then attend to the
questions it surfaces. `tick` is the same reconciliation done once, for the two
cases where no loop is running: a one-off before starting one, and diagnosis
(`--no-revive`, `--verbose`) after stopping one. Never run `tick` against a live
loop, and never start a second loop for the same repository — two reconcilers race each
other's spawn and reap phases.

## Installing and checking the asset suite

The `lotan` binary embeds the agent-asset suite it expects — skills, workflows, personas, schemas, scripts, adapter render inputs and formulas, and the harness adapters rendered from them (see [scheduler-payload.md](./scheduler-payload.md)). User scope is the default install for every repository except `tehomio/lotan`. Each invocation detects one scope from the repository it runs in through `config.ResolveLayout` and `assetroots.Resolve`; the hidden `--stealth` flag was removed and exits `2` naming the plain command before any read or write, as does `--user` on `activate` and `tiers resolve`. On `init`, `update` and `verify` the hidden `--user` is a deprecated alias for the user scope: it works anywhere (also inside a repository, with `--repo` or `$LOTAN_REPO`), never reads that repository, and prints one deprecation line to stderr.

| Scope | Detected when | Core root | Formulas | Rendered root | Tracker |
| --- | --- | --- | --- | --- | --- |
| `source` | `config.IsLotanSource(layout)` (regular `internal/payload/gen/main.go` plus `github.com` `tehomio/lotan` `origin` or `upstream` remote) | the checkout | the checkout `.beads/formulas/` | the checkout | the checkout `.beads/` |
| `consumer` | any other Git repository | `~/.lotan/user-assets` | `~/.beads/formulas` | `~/.lotan/repos/<hash>/rendered` | `<checkout>/.beads/` when present, else `~/.lotan/repos/<hash>/tracker` once `init` created it |
| `user` | outside any repository | `~/.lotan/user-assets` | `~/.beads/formulas` | `~/.lotan/user-assets/rendered` | none |

Commands behave by detected scope:

| Command | consumer repository | `tehomio/lotan` (`source`) | outside a repository (`user`) |
| --- | --- | --- | --- |
| `init` | migration, user core, formulas, user render plus Pi user settings, repo render plus `.pi/settings.json`, tracker (`bd init` under `~/.lotan` only without `.beads/`), sandbox keys in `repos/<hash>/config.toml`, registry touch, retire untracked, ignored legacy checkout `.lotan/` when no run is live; zero checkout writes | source repo scope (core only, no user overlay rendered into the checkout) | global migration, user core, formulas, user render, Pi user settings |
| `update` / release watch | binary, migration, user core (fresh install when `~/.lotan/user-assets` is empty on a host with a legacy core, user record or registered repos), re-render every registered consumer, retire untracked, ignored checkout `.lotan/` and `.beads/formulas/{lotan,mol-lotan}-*` when no run is live | binary, user core; checkout is never reconciled (after the one-time `[tracker]` seed) | binary, global migration, user core, registered renders |
| `verify` | user core, repo render, layers, sandbox, plus findings: committed `.lotan/**`, marker-bearing `.agents/{agents,agy-agents,skills}`, `.beads/formulas/lotan-*`, `.agents/overlay/`, Lotan keys in `.pi/settings.json`, non-allowlisted committed keys, misplaced lifecycle tables, legacy user core, unmigrated legacy layer files, per-repo overlay formulas | source repo scope plus misplaced lifecycle tables | user core |
| `activate` | re-render repo `.pi/settings.json` and merge user Pi bindings; passing `<profile>` exits `2` | `activate <profile>` | merge user Pi bindings |
| `tiers resolve` | user core + user layers + committed `.agents/*tiers.toml` | checkout core + layers | user core + `~/.lotan/overlay` |

Reach for `lotan update` whenever `verify` reports drift you did not make on purpose. See [scheduler-payload.md](./scheduler-payload.md) for the layout contract and asset identity; the CLI reference documents each command at [scheduler-cli.md](../.agents/docs/reference/scheduler-cli.md).

**Installing the binary (Linux, amd64):**

The sidecar check requires exactly one well-formed `<64-hex-hash>  <asset>` line naming this asset (the awk step counts only matching lines; it tests `length($1) == 64` and a hex character class rather than an interval expression (`{64}`), which some older awks, such as Debian's mawk, lack), and `sha256sum --strict -c` verifies the download and fails on any improperly formatted line in the sidecar.

Fail-closed: `set -eu` stops the script at the first failing command, and the checksum check runs in a subshell so a failure cannot reach the `install`. Save it as a script and run it with `sh`; pasted into an interactive shell, `set -e` would close that shell on the first failure.

```sh
set -eu
v=<version>    # e.g. 0.0.1-nightly.<YYYYMMDDHHMMSS>.<sha7>; `gh release list --repo github.com/tehomio/lotan`
asset="lotan-$v-linux-amd64"
d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT
gh release download "v$v" --repo github.com/tehomio/lotan --pattern "$asset*" --dir "$d"
(
  cd "$d"
  # sidecar: exactly one <64-hex>  <asset> line; --strict rejects malformed lines
  awk -v f="$asset" 'NF == 2 && $2 == f && length($1) == 64 && $1 ~ /^[0-9a-f]+$/ { n++ } END { exit (n == 1 ? 0 : 1) }' "$asset.sha256"
  sha256sum --strict -c "$asset.sha256"
)
install -m 0755 "$d/$asset" ~/.local/bin/lotan
lotan --version
lotan init --yes            # outside a repo: user scope (~/.lotan/user-assets, ~/.beads/formulas); in a consumer repo: zero-commit onboarding
lotan verify                # checks the detected scope
```

After that the binary follows releases on its own: `lotan update` swaps it in place and reconciles the user core and registered consumer renders, and a running loop's release watch does the same hourly. To follow nightlies set `[update] channel = "nightly"` in a user config layer (never the committed `.agents/lotan.toml`, which refuses it).

**Installing the binary (macOS, Apple silicon):**

The darwin/arm64 asset is neither signed nor notarized. macOS ships `shasum`, not `sha256sum`; the sidecar check is the same interval-free awk test as on Linux. Same fail-closed rules as above: save it as a script and run it with `sh`.

```sh
set -eu
v=<version>
asset="lotan-$v-darwin-arm64"
d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT
gh release download "v$v" --repo github.com/tehomio/lotan --pattern "$asset*" --dir "$d"
(
  cd "$d"
  awk -v f="$asset" 'NF == 2 && $2 == f && length($1) == 64 && $1 ~ /^[0-9a-f]+$/ { n++ } END { exit (n == 1 ? 0 : 1) }' "$asset.sha256"
  shasum -a 256 -c "$asset.sha256"
)
mkdir -p ~/.local/bin
install -m 0755 "$d/$asset" ~/.local/bin/lotan
lotan --version
lotan init --yes
```

`gh release download` normally does not quarantine the file. If you downloaded it through a browser instead, Gatekeeper refuses to open it until you run `xattr -d com.apple.quarantine <file>` - the binary is unsigned, not broken.

Self-update does not support macOS yet: `lotan update` and the release watch refuse there; re-run this snippet with the newer version.

**In this repository (`tehomio/lotan`) the detected scope is `source`.** `<repo>/.lotan` and `<repo>/.beads/formulas` are the files the payload is built from. `config.IsLotanSource` detects it only when `internal/payload/gen/main.go` is a regular file at the worktree root **and** the `origin` or `upstream` remote normalizes to `github.com` `tehomio/lotan`. `lotan verify` checks the checkout against the binary's payload; `lotan update` and the release watch target only the user scope (`~/.lotan/user-assets`) and never reconcile the checkout, so committed assets change only through a merged commit. Still start a loop only when `lotan verify` exits 0, so the loop runs the payload the checkout carries.

**Consumer zero-commit onboarding.** Every other repository is a consumer (forged source markers included). Run plain `lotan init --yes` inside the repository. It writes nothing in the checkout (`HEAD`, `git ls-files`, `git status --porcelain` and `.gitignore` stay untouched): the core payload goes to `~/.lotan/user-assets/` with repo-relative `.lotan/` references rewritten to absolute paths, formulas go to `~/.beads/formulas/`, harness assets go to the harness user directories, adapters and an activated `.pi/settings.json` render to `~/.lotan/repos/<hash>/rendered/`, `bd init` runs in `~/.lotan/repos/<hash>/tracker/` only when the checkout has no `.beads/`, and sandbox keys (`backend = "auto"`, plus `network = "isolated"` when `bwrap` and `pasta` exist) are added to `~/.lotan/repos/<hash>/config.toml` when unset. At runtime `lotan worker` exports `LOTAN_ASSETS_ROOT`, `LOTAN_RENDERED_ROOT`, `LOTAN_TRACKER_DIR`, `LOTAN_OPENSPEC_ROOT` and (for an externalized tracker) `BEADS_DIR` (`LOTAN_STEALTH` was removed). A consumer may optionally commit allowlisted overrides in `.agents/{lotan,lifecycle,tiers}.toml`, but none is required; committed `.agents/overlay/` and `.pi/settings.json` are never read, and `[repo] mode` is retired (warned about once and ignored). The full setup, user layers (`~/.lotan/overlay/` and `~/.lotan/overlay/repos/<key>/`), dotfiles backup and sandbox posture are in [Enterprise and workstation setup](./scheduler-enterprise.md#consumer-zero-commit-onboarding).

**One-time migration and seed.** `install.MigrateUserLayout` runs automatically on `init`, `update` and release-watch start (idempotent, guarded by `~/.lotan/migrations/user-scope-default-install.done` and `<RepoDir>/migrations/user-scope-default-install.done`). The same full migration (global part first, so the snapshot in step 1 is taken before anything is written below `~/.lotan/overlay/repos/`) also runs before `loop`, `serve`, `attach`, `drain start|restart`, `worker` and the in-repository `supervisor start|stop|run` load their configuration, so a hub worker upgraded straight from a release that read the committed `[tracker]` keys gets its `server` shape seeded before the worker-mode check reads the user layers; a failure there is one warning on stderr naming `lotan --repo <R> update --assets-only` as the retry:

1. Snapshots an existing `~/.lotan/overlay` once to `~/.lotan/migrations/user-scope-default-install/overlay.orig/` before its first write.
2. Copies existing user files forward only when the destination is absent (never deletes sources): `~/.lotan/{lifecycle,tiers,agy-tiers}.toml` → `~/.lotan/overlay/`, and `<RepoDir>/{lifecycle,tiers,agy-tiers,blast-radius}.toml` plus `<RepoDir>/overlay/**` → `~/.lotan/overlay/repos/<key>/`.
3. Runs a one-time seed when user layers set none: in consumers, copies committed `.agents/overlay/**`, `deploy_adapter` (written as `"deploy"` in `~/.lotan/overlay/repos/<key>/lifecycle.toml`) and `.agents/blast-radius.toml` into `~/.lotan/overlay/repos/<key>/`; in both consumers and `tehomio/lotan`, copies committed `[tracker]` `shape`, `server_host` and `server_port` into `~/.lotan/repos/<hash>/config.toml`. After that, committed copies are never read.

Legacy home-root core files under `~/.lotan/{adapters,personas,schemas,scripts,skills,workflows,pi-resources}` are retired file-by-file when their bytes match a recorded payload or carry the generated marker; `verify` reports remaining (user-edited) files as `legacy-user-core` warnings, which never change its exit status, so the post-update health probe still passes. Untracked checkout `.lotan/`, `.beads/formulas/{lotan,mol-lotan}-*` and marker-bearing `.agents/` wrappers are retired by `init`, `update` and the release watch only when no run is live (reported `deferred` otherwise).

**In-place upgrade order and rollback.** Upgrading an existing fleet from a pre-user-scope release runs in order:

1. The old binary's release watch swaps the binary.
2. The old binary's post-swap child calls (`--repo R update --assets-only --user`, then its `verify --user` health probe) succeed on the new binary: the deprecated `--user` is the user scope there, inside or outside a repository, and prints one deprecation line. The swap stands and no rollback or hold is recorded. `ReleaseWatch` advances `Current`; `SourceWatch` sees the changed executable, runs the new binary's reload preflight (which accepts old configs because `[repo]`, committed `[tracker]` keys and misplaced lifecycle tables only warn) and restarts the loop into the new binary. A supervisor self-release from an old binary (`init --user --yes`, `verify --user`) succeeds the same way.
3. At start, the new release-build loop runs the migration, user-core reconcile (fresh install when `~/.lotan/user-assets` is empty on a host with a legacy core, a user record or registered repos), re-render of every registered consumer, and untracked checkout retirement (deferred while any run is live), all before the first dispatch.
4. Untracked primary-checkout `.lotan/` and `.beads/formulas/{lotan,mol-lotan}-*` are never deleted while a run is live, so in-flight worktrees and molecules keep their copies.
5. Run dotfiles `--personal` (to sync `~/.lotan/overlay/`), then `lotan init --yes` in each repository.
6. Merge a consumer repository's asset-removal PR only once no run spawned before the upgrade is live.

*Rollback:* (1) pin or restore the previous `lotan` binary; (2) restore `~/.lotan/overlay` from `~/.lotan/migrations/user-scope-default-install/overlay.orig/` (older binaries refuse `repos/` inside the global overlay); (3) re-run the previous binary's user-scope install. The migration copies forward and never deletes the old user files.

**The Pi harness asset (Lotan).** One extension, `.lotan/harness/pi/extensions/lotan/index.js` (generated at build time from `.lotan/harness/lotan`, never committed), installs with the user/consumer scope into Pi's agent directory (`PI_CODING_AGENT_DIR`, default `~/.pi/agent`) as `extensions/lotan`. It carries OpenTelemetry delivery (subagent binding `lotan-telemetry/1`), read-only usage status from `~/.lotan/usage.json` (see [Reading the usage snapshot](./scheduler-usage-throttle.md#reading-the-usage-snapshot)), full rendered skill discovery outside `tehomio/lotan` (asking `lotan --repo <cwd> --json config --paths` for `scope` and `rendered_root`), and overlay persona registration as session-scoped runtime agents `lotan-ovl-<name>` (rewriting `subagent` calls to `<name>`). A user scope that still holds the earlier `extensions/tevel-telemetry` bundle moves it once and recoverably into `<Pi agent dir>/shachar-retired/` before Lotan is enabled. `tehomio/lotan`'s source-scope `init` and `verify` never touch Pi.

The user/consumer scope also installs and verifies [Antigravity’s native Lotan plugin](./antigravity.md#lotan-telemetry), including per-repository overlay agents `agy-ovl-<h8>-<name>.md` in `~/.gemini/config/plugins/lotan/agents/`. Source scope leaves both harnesses untouched.

**How `init` works:** `lotan init [--yes]` detects the scope and installs the payload — assets and bd formulas — for that scope so `lotan verify` passes afterwards. It applies `update --assets-only`'s write policy: missing files are written (except one behind a path component that is not a directory, or under an unresolved harness directory, which is refused and not written, exit 1), locally modified ones overwritten (after confirmation) except that a modified path which is not a regular file, or is reached through a symlinked directory, is refused and left in place (exit 1, never written), unexpected files left in place, nothing deleted, and nothing written through a symlink or non-directory below the scope root. The user core root `~/.lotan/user-assets` is created private on first install; a home path requiring shell quoting is refused with exit `1` and nothing written. When every asset already matches it writes no asset and reports "already installed"; a release build still records its version then if no release or only an older one is recorded, never over an equal or newer record. Otherwise it prints the plan on stderr and asks `Proceed? [y/N]` (a plan that only refuses asks nothing); `--yes` skips the question, and with stdin not a terminal and no `--yes` it refuses (exit 2, nothing written). In consumer and user scopes, `init` installs into `~/.lotan/user-assets/` (with absolute core references), `~/.beads/formulas/`, the harness user directories, and `~/.lotan/user-assets/rendered/`, and in a consumer repository also renders `~/.lotan/repos/<hash>/rendered/` (with `.pi/settings.json`), merges user Pi bindings, initializes `~/.lotan/repos/<hash>/tracker/` if the checkout has no `.beads/`, writes default sandbox keys when unset, touches `~/.lotan/repos.json`, and retires untracked checkout leftovers when no run is live. A marker-bearing private wrapper left under `.lotan/pi-resources/` by an older release is reported as unexpected and retired by the next `init` or `update`, while an unmarked file or a symlink there is left unjudged. A scope holding only rendered adapters and no payload-root files is not "installed" for `update`, which counts only entries under the payload roots (see [scheduler-payload.md](./scheduler-payload.md)).

**How `update` works:** `lotan update` always targets the user scope (`~/.lotan/user-assets`) in every scope, never reconciling a source or consumer checkout and never pushing branches or opening pull requests. It finds the newest release on the configured channel (`stable` by default, or `nightly`) on `tehomio/lotan` through the `gh` CLI's existing login — every `gh` call names the repository as `github.com/tehomio/lotan`, so a `GH_HOST` in the environment cannot redirect it. On the `stable` channel it takes only stable releases (every prerelease, including nightlies, is invisible to it); on `nightly` it also takes nightly prereleases. It never downgrades on either channel. It downloads the binary and its `.sha256` checksum sidecar, verifies the checksum **before executing anything**, then atomically swaps it over the running binary via a temp file and rename in the same directory. The same `gh` call fetches the release's `lotan-server-<version>-<platform>` asset and sidecar when published; it is verified and `--version`-probed the same way and renamed to `lotan-server` beside `lotan`, and both binaries are verified before either is replaced (a server checksum mismatch replaces nothing). A release without a server asset installs `lotan` alone with a note. During the rename (Expand) `update` follows both release tag families, compared by version alone: the legacy `shachar/<version>` tags (assets `shachar-*` and `lotan-server-*`) and the canonical `v<version>` tags (assets `lotan-*` and `lotan-server-*`; at an equal version the `v` tag wins). After the swap, the new binary runs `lotan [--repo R] [--json] update --assets-only` (no scope flag, one user target): it runs `MigrateUserLayout`, reconciles `~/.lotan/user-assets` (performing a fresh install when `~/.lotan/user-assets` is empty on a host with a legacy home-root core, a user record, or registered repos), re-renders every registered consumer whose rendered root exists, and retires untracked checkout leftovers when no run is live. In a consumer repository it first refuses, as `init` does, a `~/.lotan` that is not private (for example mode `0755`): exit `2` with the `chmod 700` hint, nothing written. The `--channel` flag overrides the configured channel; without it, a configuration `update` cannot load falls back to `stable` with a warning on stderr, so `update` stays the repair path. `--assets-only` refuses `--channel` (exit 2) and never loads the configuration. Unexpected files discovered under a scope root are left in place. A symlink or non-directory anywhere below the scope root is refused, and nothing is written through it. Local edits to lotan-owned assets are overwritten; rendered adapter paths without the generated-adapter marker are refused and left in place. A release build records the version that reconciled the user scope; a dev build records nothing and refuses `update` with a message pointing at `--assets-only`.

**Release channels and nightlies:** On the `stable` channel (the default), `update` and the release watch consider only stable releases; every prerelease, nightlies included, is invisible. On the `nightly` channel they consider stable releases and nightly prereleases alike (any other prerelease, such as a hand-tagged `-rc.1`, is ignored on both). Nightly versions follow the scheme `X.Y.(Z+1)-nightly.<YYYYMMDDHHMMSS>.<sha7>`, where the 14-digit UTC timestamp is the committer's time and `sha7` is the commit hash's first 7 characters. Nightlies are cut daily at 05:00 UTC from `main` by the lotan arm of the GitHub Actions workflow `.github/workflows/nightly_publish.yml` (its `0 5 * * *` schedule; a manual cut dispatches it on `main`, `gh workflow run nightly_publish.yml --ref main -f target=lotan`, where `target` is `all`, `lotan` or `shachar-image`, and the cut-by-hand procedure is in [`.agents/skills/shachar-nightly-publish/SKILL.md`](../.agents/skills/shachar-nightly-publish/SKILL.md)), skipping any day on which nothing in the repository (or its release build recipe) changed since the newest nightly. The workflow only creates the `shachar/<version>` tag; because a tag pushed with the job token starts no workflow, it then calls `.github/workflows/release.yml` with that tag (`workflow_call`, input `tag`), whose tag arm publishes it as a GitHub prerelease, never as Latest. Ordering under semver places the last stable release < any nightly < the next stable release; nightlies are ordered by their commit time. A fleet opts in through a non-committed configuration layer — `~/.lotan/overlay/config.toml`, `~/.lotan/config.toml`, `~/.lotan/overlay/repos/<key>/config.toml`, `~/.lotan/repos/<hash>/config.toml` (`local_config` in `lotan config --paths`), `$LOTAN_CONFIG`, or `--config`:

```toml
# local_config or a user config layer (refused in the committed .agents/lotan.toml)
[update]
channel = "nightly"
```

The default channel is `stable`, and `update.channel` is refused in the committed `.agents/lotan.toml` in any TOML spelling (whatever its value), so one merged line can never move every fleet on the repository onto nightlies. Older lotan binaries ignore the unknown top-level `[update]` table. A loop picks up a channel change at its next re-execution. The channel governs the binary install a loop runs, not just that checkout: every fleet and loop sharing one installed lotan binary must use the same channel. A stable-channel loop that shares a binary with a nightly-channel one (or after `lotan update --channel nightly`) runs the nightly until a newer stable is published — likewise after switching `nightly` → `stable`; the loop prints a notice on stderr at start when it runs a nightly on the stable channel, and `lotan update` prints one when the nightly stays (not when it swaps to a newer stable). Use `lotan config` to display the resolved `[update]` channel. Two more local-only `[update]` keys bound host rollback: `soak_seconds` (`0..1800`, default `0`: post-update health checks only) is the post-update soak a supervised rollout watches before it keeps a new binary, and `rollback_keep_snapshots` (`1..10`, default `3`) is how many pre-upgrade snapshots stay under `$XDG_STATE_HOME/lotan/rollback/`. Like `channel`, both are refused (exit `2`) in the committed layer. See [Lotan release build and publication](./infrastructure.md#lotan-release-build-and-publication) for the pipeline.

**The release watch:** A running loop automatically watches for new releases when the local-only `[update] auto_update = true` is set (default `false`), `[reload] enabled` is on with `--no-reload` not set (the watch restarts the loop through the reload watch), and the binary is a release build (never for dev). The watch runs once per hour, checking GitHub for a newer release on the fleet's channel. If found, it calls `update.Apply` to swap the binary, then leaves the restart to the existing binary watch, which sees the swapped bytes and re-execs the loop at the next service boundary after its usual preflight — worker panes are never restarted. Once each time a release-build loop starts (including after every such re-exec), the watch runs the migration, reconciles the user scope (`~/.lotan/user-assets`, fresh-installing when empty on a host with a legacy core, user record or registered repos) when no release or only an older release has reconciled it, re-renders every registered consumer, and retires untracked checkout leftovers when no run is live — all before the first dispatch, warning on failure without stopping dispatch. Which release last reconciled the user scope is recorded outside the scope, in `$XDG_STATE_HOME/lotan/reconciled/` (else `~/.local/state/lotan/reconciled/`), one small JSON file plus a `.lock` (waited on for at most 10 seconds; a lock still held after that fails with `reconcile record: lock <path> still held after 10s by pid N ("comm")`, writes and records nothing, and logs to stderr on loop start). Harness payload entries are reconciled and recorded with the user scope (no separate `harness-` record; two user scopes with different home directories must not share one `PI_CODING_AGENT_DIR`). If the post-swap reconcile instead refused some assets, it still recorded the new release, so nothing retries them until you remove the obstruction and run `lotan update --assets-only`. An explicit `update --assets-only` always reconciles the user scope against the running binary's payload and records its version. Outcomes are logged to the loop's stderr; a reconcile that wrote nothing is silent. The restart itself (if it occurs) is journalled as `scheduler.reloaded` / `scheduler.started` like any code reload. Self-update supports linux/amd64 only; on any other platform `Apply` fails with a de-duplicated notice and the loop stays on the running binary.

After a swap the running binary runs the new one as a child, `lotan [--repo R] [--json] update --assets-only` (no scope flag, one user target), because only the new binary carries the new payload. Its exit statuses (`0` ok, `1` refused and recorded, any other nothing recorded) are part of the cross-version contract. The checksum sidecar proves transport integrity, not provenance.


## Pane model

The scheduler runs Pi panes. Antigravity remains available for
[manual sessions](./antigravity.md#manual-named-agents).

A Build pane starts on the orchestrator persona: the persona `[worker]
orchestrator_persona` names (default `build-orchestrator`, a persona name and
never a model). Its model and effort come from that persona's merged entry for
the pane's provider in the active harness binding (the activated persona
profile, `.pi/settings.json`). The scheduler expands `{model}` in `[worker]
command` to that route, and `{effort}` to the same entry's thinking value, at
every spawn and revive. A Research pane's `{model}` and `{effort}` in
`research_command` come the same way from the `[worker] research_persona`
binding instead (see [Research panes](#pane-model)); never from the interactive
default model. It journals `persona`, `model` and
`persona_source` (`orchestrator`) on `run.spawned`, and `effort` only when the
command uses `{effort}`; new spawns write no `fallback_reason`. The bead's
`persona:<name>` label (a data label; see
[selection](./scheduler-lifecycle-selection.md)) no longer chooses the pane's
persona, model or effort. It still names the implementer: Build triage pre-fills
the direct lane's engineer from it, and Research handoff writes it. There is no
fallback persona. An orchestrator persona with no model (or no effort, for a
command that uses `{effort}`) refuses the spawn as a configuration error naming
the key, the persona and the settings path, and a binding that puts the
orchestrator on the model of a mechanical persona (`workflow-mechanic`,
`release-mechanic`) for the provider the pane is routed to is refused the same
way, through `adapters.OrchestratorFloor`; no other persona or model is ever
substituted. **Rollout window.** A scheduler from before this change keeps
choosing by label. This scheduler, run before `.pi/settings.json` carries the
persona, refuses every such spawn and starts no pane; it never falls back to the
label or to another model. See [Configuration](./scheduler-configuration-zellij-1.md)
and [Pane model journal fields](./scheduler-configuration-zellij-2.md#pane-model-journal-fields).

**Provider choice (Build and Research panes).** At every Build pane spawn,
revive and resume, and every scheduler-dispatched Research pane spawn and
revive, when the pane's command uses `{model}`, the pane picks among the
providers in the throttle's `ThrottleOrders.Providers`: the `[usage] auth_keys`
entries, in that order, that are discovered, not halted, and routable for the
pane's persona (its resolved route starts with `<provider>/`). A first pass
takes only providers below their cap in live panes. A second pass, which drops
the cap test, runs only when no discovered, un-halted provider the persona cannot
route has spare cap; otherwise the pane is **deferred** rather than push a
routable provider past its cap. Of the eligible providers it takes the one with the
lowest used percentage on its binding window, and a tie goes to the earliest key
in `auth_keys`. The provider count is open-ended: two, three or more listed
providers are chosen the same way. With the throttle off, or when no provider is
eligible, the pane takes the first routable `auth_keys` entry, or `auth_keys[0]`
when none is routable, and `anthropic` only when `auth_keys` is empty. A command using `{effort}` alone keeps `anthropic`. The
pane persona's route and effort come from
`subagents.agentOverridesByProvider[provider]` merged over
`subagents.agentOverrides`. `lotan activate <profile>` (`mise run
personas:use <profile>`) writes both tables, with `subagents.modelScope`, into
the committed `.pi/settings.json` from the tier ladder, so the committed settings
carry a table for each provider the ladder binds (today `anthropic` and
`google-ai-ultra`). Build and Research `run.spawned` and `run.revived` journal
`provider` and `cross_family`; a run journaled before the change has provider
`""` and reads as `anthropic`.

**Unroutable providers.** A discovered, un-halted `auth_keys` provider with no route for the pane persona (for Pi, no `<provider>/` entry for it in the active `.pi/settings.json`) is skipped, and the skip is reported. Each spawn, revive or resume that skips one journals a `_scheduler` `note` (once per tick per distinct message) reading `provider drift: ...`, naming the providers, the persona, the settings path and `lotan activate <profile>`. When every routable provider is at its cap while such a sibling still has spare cap, the pane is deferred: at spawn the claim is released (`spawn-deferred`; the bead is not parked and a later tick retries it), and at revive the run is reported `revive-skipped` and left lost for a later tick. A pane that starts elsewhere still journals the note.

The throttle's per-provider levels, halts and caps used above come only from the shared usage snapshot, never from a cache the harness keeps; see [Usage throttle](./scheduler-usage-throttle.md#reading-the-usage-snapshot) for which conductor writes it, how followers read it and what happens when it is missing, aged or unmatched.

**Cross-family review (`cross_family`).** Every Build pane and every
scheduler-dispatched Research pane journals `cross_family` at spawn, revive and
resume. It is `true` iff some other provider in `ThrottleOrders.Providers` (any
listed `[usage] auth_keys` entry besides the pane's own) is discovered, not
halted in this tick's orders, and routable: it has a route for the pane persona
and, for Pi settings, a `subagents.reviewerBindings` entry routing a reviewer on
that provider (a `<provider>/` model). A tier ladder binding (no settings file)
takes the persona route alone. Unroutable siblings never count.
It is `false` when the throttle orders are absent, and in API billing mode
(`[usage] mode = "api"`), which fails closed. `google-ai-ultra` is an ordinary
member of that list (see [the google-ai-ultra provider](./scheduler-usage-throttle.md#the-google-ai-ultra-provider)),
so no Antigravity-specific quota rule decides it. Inside Pi, reviewer routing
is a separate, per-call decision described next. No worktree file is swapped,
and `mirror-settings` and `--settings-swapped` are not used; worktrees remain
clean.

**Dynamic reviewer routing.** `lotan activate` writes
`subagents.reviewerBindings` into the committed `.pi/settings.json`:
`{<review-persona>: {<provider>: {model, thinking}}}`, one entry per review
persona and bound provider, from the tier ladder. On session start the Lotan
`reviewer-routing` extension registers one native Pi runtime agent per bound
provider and review persona, named `shachar-review-<provider>-<persona>`, through
pi-subagents' runtime-agent-register event, carrying that binding's model and
thinking. The review personas are `plan-architect`, `qa-breaker`,
`review-senior-engineer`, `sdet` and `test-verifier`. On each `subagent` call that targets a review
persona, the pane's provider is the live session's provider (`anthropic-account-N`
reads as `anthropic`), else the run journal's spawn provider. Every other bound
provider is weighed by its headroom in `~/.lotan/usage.json`, and the
available one with the lowest used percentage takes the review, routed to its
`shachar-review-<provider>-<persona>` agent (ties keep bindings order). When no
other provider is available, or the snapshot is absent or stale, the call goes to
the pane's own provider. No worktree settings file is involved.

While the `google-ai-ultra` → `agy` fallback is active (the pane's spawn
journaled `agy_fallback: true`, or `~/.lotan/agy-fallback.json` is latched), the
same extension also routes to `lotan-agy-<persona>` agents: `external-cli`
runtime agents backed by `.lotan/scripts/antigravity_delegate/launch.mjs`,
registered for each delegable review or build persona (the canonical ones plus
`add`-mode overlay personas) with a discoverable `agy-<persona>.md`: in the user
plugin directory `~/.gemini/config/plugins/lotan/agents/` or
`~/.gemini/config/agents/`, or under a directory `.agents/agents.json` names
inside the worktree (the tracked `.agents/agy-agents/`; a symlink escaping the
worktree is rejected). With none discoverable nothing registers and calls stay
on Pi/Claude. `launch.mjs` resolves the model and effort with `lotan tiers
resolve --agy <persona> --json`, so a linked worktree without `.lotan/` still
resolves. Blocking single calls go out as `{ async: false, tasks: [{ agent,
task }] }` (the `pi-subagents` 0.91 shape). The pane's logical provider then comes
from the journal first. An `anthropic` pane keeps builders on Claude and sends
reviews to `agy` when its Gemini quota is the healthiest non-self choice; a
latched `google-ai-ultra` pane sends delegable builders to `agy` and reviews
to native Claude. Native `google-ai-ultra` reviewers are never chosen during
the fallback, and a call `pi-subagents` cannot run as `external-cli` (model or
other overrides, unresolved placeholders, input over 16 KiB) stays on Pi/Claude.
The latch is read at every launch, never baked into settings: a reviewer
launched under its own name (which `pi-subagents` would otherwise resolve
through the rendered `agentOverridesByProvider` table, binding an `anthropic`
session's reviewers to `google-ai-ultra`) or under its
`shachar-review-google-ai-ultra-<persona>` agent goes to the pane's own family
or `agy`; when no own-family runtime agent is registered for it the call is
pinned to the reviewer's own-family `reviewerBindings` model. A reviewer
launched with a `google-ai-ultra/...` `model` pin (on the call, in its
`options`, or on a task or chain item) has that pin replaced with the
`reviewerBindings` model of the provider it is routed to; a call-level pin
first moves onto each nested item, so other personas in the call keep it. Any
other pinned `model` is still the caller's choice. Once the latch expires the next
launch routes cross-family again with no new render. A `subagent` result that
reports a `google-ai-ultra` HTTP 429 is recorded in the latch (a foreground
child loads no Lotan extension), and once the latch holds the result gains a
note telling the caller to retry the launch unchanged without asking anyone;
the retry routes to Claude or `agy`. A session running on `google-ai-ultra`
itself (a background child or a pane) that gets a 429 while the latch holds
switches to its Claude `reviewerBindings` model before Pi's automatic retry.
The same extension latches the fallback itself: two `google-ai-ultra` HTTP 429s
within five minutes, or one monthly-quota 429, set the file under its lock.
`lotan fallback status` explains an active or forced latch that is not
effective with an `effective_reason` in its JSON (and in parentheses in the
text): `api-billing-mode`, `policy-off`, `provider-unconfigured`,
`outside-repo-unconfigured` (no Git repository here, so `auth_keys` is
unresolved; pass `--repo <target>`) or `agy-unavailable`. It is absent when the
fallback is effective or inactive.

For Pi, plain `lotan activate` in user or consumer scope merges the ladder's
`subagents` bindings into `$PI_CODING_AGENT_DIR/settings.json` (no
`modelScope`, every other key kept; in a consumer repository it also re-renders
`~/.lotan/repos/<hash>/rendered/.pi/settings.json`). When an activation
changes or drops a model binding the file held (for example a hand edit), it
first copies the file to `settings.json.bak-<UTC stamp>` and prints one
`activation: replaced N model binding(s) ...` line to stderr naming the
entries and the backup. The same holds for source-scope `lotan activate
<profile>` and `lotan init` on the checkout's `.pi/settings.json`, for
`lotan update` re-rendering registered consumers, and for the release
watcher's re-render (its notice goes to the loop's stderr). Plain `lotan init`
installs inlined persona agents under `$PI_CODING_AGENT_DIR/agents/lotan/` and
`~/.gemini/config/plugins/lotan/agents/` (plus per-repository overlay agy
agents `agy-ovl-<h8>-<name>.md`). The reviewer-routing extension reads bindings
from `$LOTAN_RENDERED_ROOT`, then the detected rendered root (or the checkout's
`.pi/settings.json` in `tehomio/lotan`), then the user settings file, and
registers overlay personas from the rendered root as session-scoped runtime
agents `lotan-ovl-<name>` (rewriting `subagent` calls to `<name>`). Source-scope
agy agents live in the tracked `.agents/agy-agents/`; see
[scheduler-payload.md](./scheduler-payload.md#user-scope-persona-agents).

**Research panes** are routed like Build panes when `[worker] research_command`
uses `{model}` (see Provider choice above): they flip provider by headroom, and
their `run.spawned` and `run.revived` journal `provider` and `cross_family`. Their
`{model}` and `{effort}` come from `[worker] research_persona` (default
`architect`), never from the orchestrator persona, and the orchestrator floor
does not apply to them. A `research_command` with neither placeholder runs on
`anthropic` with no persona resolution. Research panes never get a model or
effort from the interactive default. Fleet panel 48 counts a Research fallback
under the label `research`.

## Spawn budgets, the run summary and approvals

- **Spawn budget.** `[spawn_budget]` (`default_seconds`, `frontier_seconds`,
  `personas`, `tiers`) bounds how long a persona spawn may run; `[top_tier]
  tier` names the tier whose personas are frontier, by resolved tier only
  (`[top_tier] frontier_persona` is a retired key: accepted and ignored). A
  Build pane's budget keys on the
  orchestrator persona it started on, and `run.spawned` carries that persona's
  `tier`. The
  pane sees its budget as `LOTAN_SPAWN_BUDGET_SECONDS`. The scheduler backstop
  re-dispatches a pane silent for a whole budget once (`run.respawned`), then
  journals `run.exhausted` and parks it `needs-human`. See
  [Configuration](./scheduler-configuration-zellij-1.md#spawn_budget-and-top_tier)
  and [Stalled panes](./scheduler-input-failures-2.md#the-spawn-budget-backstop).
- **`run.summary`.** When a Build run (`lotan-build` or `lotan-build-direct`)
  ends, the scheduler journals one `run.summary` with `formula`, `outcome`,
  `lane` (`single`, `multi`, `direct`, or `unknown`), `packages`,
  `wall_clock_seconds`, `step_durations`, `stalls`, `lost`, `respawns` and
  `adherence`. `step_durations` and `lane`/`packages` come from the shared run
  record fold: durations are keyed `<workflow>.<step>` (for example
  `build.verify`, `pull-request.create`), each the seconds of that step summed
  over invocations, arms and time classes, and an end report closes its workflow
  instead of absorbing later parked time. A run the record classifies as a
  deploy workflow gets no `run.summary`. It feeds `lotan.run.wall_clock` and the
  fleet dashboard; see
  [the observability contract](../.agents/docs/reference/shachar-observability.md#metrics-r5).
  `adherence` scores how closely the run followed its workflow with five
  components: `poured` (a molecule was declared for the run, or it reported a
  `build-direct.` position), `personas_spawned`, `position_reports`,
  `review_gate_ran` and `final_verb`. The normal producer journals the summary
  when a Build run's bead closes, with outcome `bead_closed`; explicit
  `lotan archive` also ensures one exists before moving the run directory,
  using outcome `archived` unless the bead is already closed. Repeated archive
  attempts do not duplicate it. Archive summary-write failures stop the archive;
  run-record finalization failures remain warnings. `lotan release` does not
  summarize a handback. Off-workflow-held runs and deploy workflows are excluded.
  No historical backfill is performed: archived runs predating this producer
  remain without a summary. The report consumer is the scheduler's
  `run.summary` journal reader, which feeds `lotan.run.wall_clock` and the fleet
  dashboard. A run with no `run.summary` (a parked, live or lost run, including
  an off-workflow-parked run) has its score read with the
  read-only `lotan adherence <run-id> [--json]`, which derives it from the run's
  journal and the scheduler run's `molecule.poured` records naming the run and
  writes no journal record; see the
  [CLI reference](../.agents/docs/reference/scheduler-cli.md#adherence--score-how-closely-a-build-run-followed-its-workflow).
- **Off-workflow park.** <a id="off-workflow-park"></a>A Build run whose state
  shows a pull request while the journals, over the whole run across respawns and
  revives, hold neither a Build position report (a `worker.phase` in the run's
  journal whose phase begins `build.` or `build-direct.`) nor a declared
  molecule (a `molecule.poured` in the scheduler run's journal whose `poured_by`
  names the run) is parked `needs-human` with reason token `off-workflow`, and its
  pane is closed, in the tick that first sees the pull request. The pull request,
  branch and worktree are kept, and the run is not accepted as done, even if its
  bead closes or its pull request merges, until a person clears the block. The
  rule is unconditional and has no config key. See
  [Blocked runs](./scheduler-input-failures-1.md#blocked-runs).
- **Research approvals.** The [hub dashboard](./scheduler-web.md) lists each
  Research run waiting at approval with its open findings.

## Run records and workflow baseline

At archive, lotan folds each Research, Build or Deploy run into schema-v1
`record.json` and journals a `run.record` header after the file is written.
The record summarizes time classes, workflow/step/phase rows, counts, tokens,
quality signals, PR facts and the configuration fingerprint. Missing evidence
is represented by nulls and named gaps, not invented values. It contains no
prompt, message, tool, question, title or finding text and no dollar amount.
The archive is authoritative; finalization errors are reported but do not stop
archiving, and a retry with a `run.record` header does not record it again.

The fingerprint hashes the first spawn's lotan version and formula/persona
file hashes, persona/provider/model/effort/tier rows collected across spawns,
and the first reported usage harness (falling back to manual spawn harness
keys). Its `composite12` is the first 12 hex digits of SHA-256. Later spawn
version and file drift rows are recorded separately, not included in the
composite; persona rows from later spawns are included. Missing observations
remain missing; the archiving binary is not evidence of the run's configuration.

`lotan baseline build [--no-write] [--json]` atomically rebuilds the derived
`<state-dir>/baseline/baseline.sqlite` from archived journals and records.
Missing records can be backfilled as derived records without replacing existing
files; `--no-write` suppresses that archive backfill, not the dataset rebuild.
`lotan baseline report --since TIME --until TIME [--json]` reports the last
built SQLite dataset; `lotan baseline compare --a SEL --b SEL --since TIME
--until TIME` compares arms from that dataset (see `--help` for options).
Neither reads the live archive: rerun `build` after archive changes. Selectors
are `all` or comma-separated
`key=value` terms: fingerprint, shachar_version, harness, persona, provider,
model, effort, tier, origin, controlled or derived. Persona terms must match
one observed persona row. Fingerprint selectors match prefixes. Comparisons
need sufficient eligible observations; gaps and open late-signal windows limit
inference, not proof of equivalence. Compare applies pricing when it runs.

For a manual session, `lotan baseline fold --manual-journal FILE` validates
and imports one journal into the archive as a manual record; then rebuild the
dataset. The input must start with `run.spawned`, end with `worker.finished`,
use monotone UTC timestamps and the allowed event/data vocabulary, with
consistent run and root identities. Limits are 8 MiB, 20,000 lines and 64 KiB
per line. Invalid input is refused. See the [manual trace and metric
reference](../.agents/docs/reference/shachar-observability.md) and
[package notes](./scheduler-package-notes.md#internalbaseline).

## DevOps velocity

`lotan devops record --format junit|go-test-json|generic` parses CI or test
output into `lotan.devops.report/v1` JSON, optionally persisting to local
`~/.lotan/repos/<key>/devops.sqlite` (`--store`) or pushing to a hub ingest
endpoint (`--push`). `lotan devops check` evaluates committable `[devops]`
SLOs (and open regressions with `--fail-on-regression`), exiting `0` on pass or
when disabled, `1` on breach/regression, and `2` on usage, config or parse
errors. `lotan devops status` and `lotan devops report` summarize velocity,
SLOs, flakes and open regressions from local storage (`--local`) or the hub
(`--hub-repo`). `lotan supervisor devops [--json]` inspects the local-only
`[supervisor.devops]` plugin configuration (`lotan.supervisor.devops/v1`).

## Worktree lifecycle

Scheduler trees sit under `[worktree] root` (default `..`), named by
`name_template` (`tevel-sched-{slug}`) on the `branch_template` branch
(`sched/{slug}`); both templates also expand `{bead}`, `{external_ref}` and
`{external_slug}` (see [Importing external tickets](./scheduler-import.md)).
Workflow trees (Build `build-*` and `pkg-*`, Research and
review trees) sit under `<repo>/.worktrees/<goal-bead>/` and their formula
removes them; other entries there (for example `.worktrees/_briefs`) are shared
scratch.

Four things remove a tree:

- **Reap**, with `remove_on_archive` (default true): `dropWorktree` removes a
  tree only when every molecule the run declared is closed or `bd` reports it
  not found (a burned wisp counts as finished; any other read failure counts as
  open). It never forces. A dirty tree is reported `worktree-kept` (uncommitted
  changes) and left for the sweep. No branch is deleted.
- **The formulas**, which remove their own trees.
- **`lotan release --remove-worktree`**, the manual route, unchanged and
  distinct from the sweep.
- **The worktree sweep.** The dead-worker release and the throttle handoff
  archive a run and keep its tree on purpose; the sweep removes it once the bead
  is closed.

The loop runs the sweep as tick phase 10.5 (`sweepWorktrees`,
`internal/scheduler/worktreesweep.go`), after reap (10) and before spawn (11),
only when `[worktree] sweep_enabled` is set, and at most once per 15 minutes per
scheduler process. The interval is an in-memory code constant: a fresh or
restarted scheduler sweeps on its first tick, and several processes each sweep,
serialized by the lock. A hand-run `lotan tick` that no conductor serves
builds a fresh scheduler every time, so with `sweep_enabled` on it sweeps on
every run. The tick report carries `worktree-removed "<path>
(<reason>): <detail>[ saved as <ref> at <hash>]"` and `worktree-kept "<path>
kept (<reason>): <detail>"` (a report-only verdict reads `<path> reported only
(<reason>): <detail>`). A failed entry is the tick error `<subject>: worktree
sweep failed on <path>: <err>`, and a pass that cannot run is the error
`worktree sweep could not run: <err>`. The sweep never fails the tick. The
subject is the run id, else the bead id, else the kind. It adds no action or
journal event kind.

The rule, in order; the first match decides (verdicts are reap, keep and report;
the reason names are the ones the report prints). Every candidate but a hidden
ref goes through it:

1. A live run owns it: keep, `live-run`.
2. The process probe fails, or a process's working directory is inside it:
   keep, `in-use`. A working directory the sweep detects protects its path, and
   a probe that fails keeps every path. On Linux the probe reads `/proc` and
   skips a process whose working directory cannot be read only when it exited,
   is a zombie, belongs to another user (real and effective user IDs both
   differ), or is a same-user process whose read was refused (`EACCES`, a
   non-dumpable process) while its `status` parses and the sweeper can read its
   own `/proc/<self>/cwd`. On macOS it runs `lsof -a -w -n -P -d cwd -F pn -u
   <uid>` (5 s limit) and fails unless the output lists the sweeper's own
   working directory.
3. An unmapped directory: empty, reap `empty-dir` unless the inventory flagged
   it (an identity mismatch, an unregistered worktree or a quarantine), in which
   case report `unmapped`, and it holds its goal dir; non-empty, report
   `unmapped`.
4. A tree whose run record names no bead: report `unmapped`. Bead-less scratch
   goes to 6.
5. The bead: `bd` reports it missing, report `bead-not-found`; unreadable, keep
   `bead-unreadable`; not closed, keep `bead-open`.
6. Scratch: it holds a checkout at any depth or cannot be walked, keep
   `contains-checkout`; its newest modification is within `sweep_grace_days`,
   keep `scratch-fresh`; otherwise reap `scratch-aged`.
7. A tree git registers no HEAD for: report `unmapped`.
8. The merged read fails (`gh`): keep `merge-unknown`. Merged and clean: reap
   `merged`; the tree and its local branch go. Unmerged and clean: reap
   `saved-clean` at once, without waiting `sweep_grace_days`: its HEAD is
   saved and commented as in 9 and the tree and branch go; a tree that gained a
   commit or a change since it was classified is kept.
9. Dirty (merged or not): `closed_at` unreadable, keep
   `closed-at-unknown`; within `sweep_grace_days` of `closed_at`, keep
   `grace-pending`; past it, reap `saved-after-grace`: the tracked and untracked
   (not gitignored) changes are committed, the work is published under
   `refs/lotan/reaped/<branch>` (a detached tree: `refs/lotan/reaped/detached/<dir>`),
   the bead gets a `lotan-sweep-saved <hash>: ... restore with git branch
   <name> <ref>` comment, the branch is deleted and the tree removed. Refs a
   pre-Lotan sweep saved under `refs/shachar/reaped/` are listed, kept and
   expired by the same rules.

A retired molecule root (retired by the board, the goal bead or an archived
summary) goes through 1 and 2, where only a live run naming its own path holds
it, and then: no readable `retired_at`, keep `retired-at-unknown`; within
`sweep_grace_days` of it, keep `retired-grace-pending`; past it, a tree is
reaped `saved-after-grace` as in 9, scratch goes to 6, an empty generation dir
is reaped `empty-dir`, and anything else is kept `retired-retained`.

Merged means the tip is an ancestor of `refs/remotes/origin/main`, or `gh`
reports a MERGED pull request whose head commit equals the tip. A goal
directory, judged after 1, 2 and 5, is reaped as `goal-closed` only when every
entry under it is reaped or fresh scratch and none holds it; otherwise it is
kept as `has-trees`. A hidden ref (no in-use check) is kept as `ref-in-use` when
a tree's HEAD or a branch tip is that commit, or it was saved this pass, kept as
`ref-retained` while younger than `sweep_ref_retention_days`, and otherwise
reaped as `ref-expired`; a re-save restarts its age. The entry kinds are
`scheduler-tree`, `workflow-tree`, `goal-dir`, `scratch`, `unmapped-dir` and
`hidden-ref`.

The sweep is two halves. `Plan` only reads: git with `GIT_OPTIONAL_LOCKS=0`,
`bd show`, the `gh` merged-pull-request read and `/proc`. `Apply` holds a
blocking exclusive `flock` on `<git common dir>/lotan-worktree-sweep.lock` (and
on the legacy `shachar-worktree-sweep.lock`, so an older binary's sweep never
overlaps it) for the whole pass, keeps a comment-receipt ledger in
`<git common dir>/lotan-worktree-sweep-commented` (carrying over the receipts of
a legacy `shachar-worktree-sweep-commented`), and acts on trees, then
goal directories, then scratch and empty directories, then hidden refs. Before
touching a tree it re-reads the bead, the board, the in-use probe and the tree's
identity, moves the tree aside to `.lotan-sweep-<base>` (a legacy
`.lotan-sweep-<base>` is recognized too), re-reads it there and
moves it back on any change. It never forces, and deletes a branch only while it
still points at the classified or saved commit. One failure never stops the
rest, and the pass ends with `git worktree prune`. Each entry's outcome is
removed, kept or failed. The sweep never pushes, fetches or deletes a remote
branch. One residual remains: a commit on a detached tree in the instant after
its last read. `internal/scheduler` imports `internal/worktreesweep` (through
the `WorktreeSweeper` interface), never the reverse.

The three keys under `[worktree]` (`sweep_enabled`, `sweep_grace_days`,
`sweep_ref_retention_days`) are described in
[The `[worktree]` sweep keys](./scheduler-configuration-zellij-1.md#the-worktree-sweep-keys).
`lotan worktrees [--apply]` lists the verdicts, or with `--apply` runs the
sweep now; see the
[CLI reference](../.agents/docs/reference/scheduler-cli.md#worktrees--list-and-run-the-worktree-sweep).

**The first pass acts on the whole backlog.** With the default on, the first
pass after the binary update removes every merged tree, saves and removes every
clean unmerged tree and, for beads closed over `sweep_grace_days` ago, every
dirty tree. The
first pass is the first sweep by the new binary, and a loop with `[reload]
enabled` (the default) gets that binary on its own: its release watch installs
the release within the hour and the loop restarts into it, so unless you act
first, the loop's first tick on the new release is the first pass. To look
before it runs, stop the loop (or pin it with `--no-reload` or `[reload] enabled
= false`) before the release lands, and run no `lotan tick` after updating
until you have looked. Then run `lotan update`, set `sweep_enabled = false` in
the home-local layer, run `lotan worktrees` to see the list, copy any scratch
you need, and remove the override (or leave it) before you restart the loop with
reload back on. Do not add `sweep_enabled` while any older binary still runs: it
refuses the key as unknown and fails to load the config,
and an older loop will not reload into the edit. The key
holds off only the loop and a hand-run `tick`, not a manual `lotan worktrees
--apply`. Aged scratch and goal
directories are removed without being saved, and a save holds only tracked and
untracked (not gitignored) changes. Without `/proc`, every tree, goal
directory, scratch path and unmapped directory is kept `in-use`, but expired
hidden refs are still deleted. Saved work is a local, unpushed ref. Restore it in
the same repository with `git branch <name> <ref>`, with the ref exactly as the
sweep printed it (`refs/lotan/reaped/<branch>`, legacy `refs/shachar/reaped/<branch>`,
or `.../detached/<dir>`),
before the retention ends; after that the commit lives only until `git gc`.

## Disk space management

Long-running fleets fill the workstation disk with build trees, toolchain caches
and old run state. The disk hygiene pass (`internal/disk`) bounds them and, when
a filesystem still runs short, holds new work instead of killing running work.

**The loop pass.** Tick phase 10.6 (`internal/scheduler/disk.go`) runs after the
worktree sweep (10.5) and before spawn (11) whenever `[disk] enabled` is true
(the default). It probes free bytes and free inodes with `statfs` on the
filesystems of the worktree root, the state dir, the cache dir and `[disk]
tmp_dir` (one probe per device; a filesystem that reports no inodes, such as
tmpfs, is judged on bytes only), reclaims, probes again, and writes
`<state dir>/disk-state.json` (mode `0600`). Reclaim runs in this order: the
worktree sweep, the idle-worktree artifact strip, the ambient caches, archive
retention, the bench store, the `/tmp` sweep and Git maintenance. It is due on a
soft or hard shortfall and otherwise every `hygiene_interval_minutes`.

- **Soft shortfall** (below `soft_min_free_gib`, `soft_min_free_percent` or
  `soft_min_free_inode_percent`): reclaim, and keep admitting spawns.
- **Hard shortfall** (below the `hard_min_free_*` floors): emergency reclaim
  first (`go clean -cache`, `uv cache clean` and `npm cache clean --force` when
  installed, the golangci-lint cache and aged `~/.cargo/registry/{cache,src}`
  entries; `~/.cargo/credentials*`, `config.toml` and `bin/` are never
  touched). If a filesystem is still below its hard floor afterwards the loop
  holds: new spawns, research dispatches and hub-worker leases are rejected with
  a `disk hold` reason, the tick reports `disk-hold-entered`, the scheduler
  journals `disk.hold_entered` once, and the supervisor status collector raises
  `status:disk:<repo>` once per episode. No running worker is stopped, parked or
  signalled.
- **Recovery** needs free space of at least the hard floor plus
  `recovery_hysteresis_gib` (and, with inodes measured, the inode floor plus
  `recovery_hysteresis_inode_percent`). The hysteresis is clamped on small
  volumes to the gap between the soft and hard floors. The tick then reports
  `disk-hold-cleared` and journals `disk.hold_cleared`; a loop that restarts
  during a hold inherits it from `disk-state.json` without a second
  `disk.hold_entered`.

Ambient caches are bounded to a 75% low watermark once one passes its cap (or
holds entries older than `cache_max_age_days`): `GOCACHE` (`$GOCACHE` or
`~/.cache/go-build`) loses its oldest-modified files inside the `00/`..`ff/`
shard directories and never `trim.txt`, `testexpire.txt`, locks or symlinks.
Scheduled trims never evict `GOCACHE` or `golangci-lint` shard entries modified
within the last 24 hours, even when the cache is over its cap: Go only refreshes
a cache entry's mtime about once per hour, so an entry read by a running compile
or link can appear over an hour old; the 24-hour floor keeps every active build
entry intact. `uv` and `npm` are trimmed the same way with a 1-hour active-entry
floor (`uv cache prune`
runs first with a short `UV_LOCK_TIMEOUT` and a hard per-command deadline, and
is skipped when another process holds the `uv` cache lock so the age and size
trim still runs). Emergency toolchain cleans (`go clean -cache`, `uv cache
clean`, `npm cache clean --force`) carry per-command deadlines—if `uv cache
clean` hits a held `$UV_CACHE_DIR/.lock`, it falls back without error to
evicting aged (`>1h`) `archive-v*`, `wheels-v*`, and `simple-v*` entries—and
each tick's entire disk hygiene pass is bounded to 30 seconds so no reclaim
step can hold up hub lease acknowledgement. The `/tmp` sweep prunes dead
top-level temp trees and descends one level into `pytest-of-*` containers to
prune dead `pytest-*` session subdirectories (and their `.lock` siblings) whose
owning PID is dead and which hold no open file handles, tightening the idle-age
threshold for provably dead sessions under hard pressure. `~/.cargo` is left to
Cargo outside the hard floor. Trimming is
serialized host-wide by `~/.lotan/disk-gc.lock`: a scheduled pass that finds it
held skips, a manual or emergency pass waits. The artifact strip removes the
gitignored `[worktree] artifact_dirs` (nested at any depth) from linked
worktrees that no live run owns (parked or archived runs, dead workers, trees in
their closed-bead grace); a tree with a process in it is skipped, and a
directory is kept when it is not gitignored or `git ls-files` lists anything in
it (a force-added file).

**`[disk]` configuration.** The `[disk]` table is local-only: a committed
`.agents/lotan.toml` that carries any `disk.*` key is refused before decode
(exit 2, naming the key and the home-local file, never the value). The keys and
defaults are:

| Key | Default | |
| --- | --- | --- |
| `enabled` | `true` | Gates the loop pass and the hold |
| `hygiene_interval_minutes` | `15` | Scheduled reclaim interval |
| `soft_min_free_gib` / `_percent` / `_inode_percent` | `30` / `15` / `10` | `0` turns a floor off; the effective byte floor is the smaller positive of the GiB and percent values |
| `hard_min_free_gib` / `_percent` / `_inode_percent` | `15` / `5` / `5` | Must not exceed the matching soft floor |
| `recovery_hysteresis_gib` / `_inode_percent` | `2` / `1` | Margin above the hard floor before a hold clears |
| `cache_max_age_days` | `14` | `0` turns age eviction off |
| `gocache_max_gib`, `golangci_lint_cache_max_gib`, `uv_cache_max_gib`, `npm_cache_max_gib` | `10`, `2`, `5`, `2` | `0` turns a cap off; on hosts with many concurrent Go slots (e.g. 6–8+), raise `gocache_max_gib` to ~3–4 GiB per busy slot (`20`–`30` GiB) so the active 24-hour working set fits under the cap |
| `archive_max_days`, `archive_max_gib` | `30`, `2` | Archive retention; an archive whose `summary.json` names a worktree still on disk is kept |
| `handoff_archive_max_days` | `30` | Archived session handoffs (`~/.lotan/handoffs/<project>/archive/*.md`) older than this are pruned; `0` turns pruning off; active handoffs, non-`.md` files and symlinks are never touched |
| `bench_max_runs`, `bench_max_days`, `bench_max_gib` | `50`, `30`, `1` | `bench.sqlite` pruning; `running` benchmarks are never deleted and `VACUUM` waits for space |
| `git_maintenance_enabled`, `git_maintenance_interval_hours` | `true`, `24` | Serialized `git maintenance run --auto` (never `--prune=now`) |
| `tmp_dir`, `tmp_min_age_minutes` | `""` (the system temp dir), `120` | The `/tmp` sweep shared with `[supervisor.host_hygiene]` |

Two committable `[worktree]` keys steer the strip: `strip_artifacts_enabled`
(default `true`) and `artifact_dirs` (default `target`, `node_modules`, `.venv`,
`.gradle`, `dist`, `build`, `.next`, `.nuxt`, `__pycache__`, `.pytest_cache`,
`.mypy_cache`, `.ruff_cache`; plain names only, no separators, globs, `.`, `..`
or `.git`). `sweep_grace_days` now defaults to `1`.

**`lotan disk` and `lotan disk gc`.**

- `lotan disk [--json]` reports the monitored filesystems, the hold state and the
  bytes held per category (worktrees, artifacts, caches, archive, handoff archive, bench, `/tmp`).
  It is read-only and prints `lotan.disk/v1` with `--json`.
- `lotan disk gc [--json]` plans reclaim and changes nothing.
  `lotan disk gc --apply [--json]` reclaims now under the host lock, escalating
  to the emergency pass at the hard floor, records the pass in
  `disk-state.json`, and exits 2 if any reclaim action failed (the report is
  still printed). It prints `lotan.disk.gc/v1` with `--json`. Unlike the loop
  pass it also runs the worktree sweep itself.
- `lotan status` carries a `disk:` line (free space per filesystem, led by a soft
  warning or the active hold) and, with `--json`, a `disk` object built from
  `statfs` and `disk-state.json` without walking any directory.

The OTLP gauges `lotan.host.disk.{available_bytes,total_bytes,free_inodes,total_inodes,hold}`
(per `lotan.disk.mount`) and the counters `lotan.disk.reclaimed_bytes` and
`lotan.disk.reclaim_runs` report the pass.

## Hub server (`lotan-server`)

`lotan-server` (`cmd/lotan-server`) is the hub that lotan loops
register with and that serves the browser dashboard. It ships in every release
beside `lotan`, and `lotan update` installs it beside `lotan` from the same
release. The elected conductor of each `lotan loop` connects to it only when
`[server] enabled = true` (default `false`; user-wide (`~/.lotan/config.toml` only), local-only), at `[server] address`
(default `127.0.0.1:7420`), best effort, with the bearer token read from
`[server] token_file`; it starts a missing hub only when `auto_start = true`. The
hub requires that token unless it is started with `--insecure-no-auth`. See
[Hardened defaults and homelab opt-in](./scheduler-enterprise.md#hardened-defaults-and-homelab-opt-in). Running
the hub, its flags, HTTP API, the dashboard screens, the frontend build and the
Research request flow are in [Hub dashboard](./scheduler-web.md).

## Detailed scheduler references

The scheduler is documented in focused pages so each page stays easy to read. lotan emits OpenTelemetry (see [Telemetry](./scheduler-package-notes.md#telemetry)).

- [Go internals](./scheduler-go-internals.md) — module layout, test doubles, [fake containment](./scheduler-go-internals.md#fake-containment), package doc comments, conductor seams
- [Package behaviour notes](./scheduler-package-notes.md) — per-package operator-observable behaviour, telemetry
- [The bundled asset payload](./scheduler-payload.md)
- [The conductor](./scheduler-conductor.md)
- [The run lifecycle and selection](./scheduler-lifecycle-selection.md)
- [Drains: the drain list and the `lotan drain` commands](./scheduler-drains.md)
- [The drain list at tick time](./scheduler-focus-ownership-1.md)
- [Run ownership](./scheduler-focus-ownership-2.md)
- [Importing external tickets: `lotan import github|external`, `external_ref` propagation](./scheduler-import.md)
- [Pause: stop admitting new work while runs in flight drain](./scheduler-pause.md)
- [Hub dashboard: the fleet board in a browser](./scheduler-web.md)
- [Agentic benchmark suite (`lotan bench`)](./scheduler-bench.md): dataset authoring, ablation matrices, cost guardrails and snapshots
- [Video generation](./scheduler-videos.md): slide-deck rendering, HyperFrames composition, Kokoro/Piper voice synthesis and `ffprobe` validation
- [Pane and tab titles](./scheduler-pane-state-1.md)
- [When a tick throws](./scheduler-pane-state-2.md)
- [Recovery Reload](./scheduler-recovery-reload-1.md)
- [Reloading its own code](./scheduler-recovery-reload-2.md)
- [Keeping the scheduler's own context small](./scheduler-context-maintenance-1.md)
- [When the instructions change](./scheduler-context-maintenance-2.md)
- [Refreshing live checkouts](./scheduler-checkout-refresh.md): workers receive a targeted sync commit (never a rebase) carrying only the changed watched paths, reported to the pane as a `SyncNotice`; the primary checkout ignores untracked `.beads/` and `.pi/`, fast-forwards ref-only when another branch is checked out, and otherwise tries `--ff-only` then a clean merge, spawning a bounded `main-sync` pane only on real conflicts or blocking tracked edits.
- [Human input](./scheduler-input-failures-1.md) — `blocked` and `exhausted` parking reports, the own-run guard and `--human`, human-gated parks and the blocker comment
- [Stalled panes](./scheduler-input-failures-2.md)
- [Wedged panes](./scheduler-input-failures-3.md)
- [Usage throttle](./scheduler-usage-throttle.md)
- [Multi-Harness & Antigravity (`agy`) Fleet Operations](./scheduler-agy-fleet.md) — multi-harness config, ACP worker IPC and retry, dual-family `agy-gemini`/`agy-claude` throttling, watchdog, `lotan attach --run`, fleet metrics/audit, and troubleshooting
- [Dead workers](./scheduler-safety-resources-1.md), and [claims that never got a pane](./scheduler-safety-resources-1.md#claims-that-never-got-a-pane) after a restart
- [Permissions and guardrails](./scheduler-safety-resources-2.md)
- [The host prerequisite for L2](./scheduler-safety-resources-3.md)
- [Reaping](./scheduler-safety-resources-4.md)
- [Enterprise and workstation setup](./scheduler-enterprise.md): consumer zero-commit onboarding, dotfiles backup of `~/.lotan/overlay`, hardened defaults and homelab opt-in, enterprise LLM bindings, overlays, review stances and hooks, the forge review loop, API spend caps, sandboxing and notifications
- [Configuration](./scheduler-configuration-zellij-1.md)
- [Zellij specifics](./scheduler-configuration-zellij-2.md)
- [Layout](./scheduler-configuration-zellij-3.md)
- [Multiplexer backends: herdr](./scheduler-multiplexer-herdr.md)
- [Multiplexer backends: herdr-core](./scheduler-multiplexer-herdr-core.md)

## Preserved section anchors

`internal/scheduler`'s tick includes usage-throttle phase 0.5 (subscription billing mode only), park phase 3.5 (`parkRuns`, which culls blocked and exhausted runs' panes, flags human-gated parks, posts the blocker comment and feeds the conductor's home-pane alert; see [Blocked runs](#blocked-runs)), the worktree sweep phase 10.5 (`sweepWorktrees`, run after reap in `tick.go`; see [Worktree lifecycle](#worktree-lifecycle)), the disk hygiene phase 10.6 (`checkDisk`; see [Disk space management](#disk-space-management)) and the interval tracker commit 13b (`trackerphase.go`, run after `refreshCheckouts` in `tick.go`; see the [`[tracker]` config](./scheduler-configuration-zellij-1.md#tracker)), and `internal/terminate` adds a pid tie check — see [Package behaviour notes](./scheduler-package-notes.md#internalterminate). Existing links to scheduler section anchors remain valid here; follow the linked reference for the full section.

<a id="adopt-and-revive"></a> [Adopt and revive](././scheduler-pane-state-1.md#adopt-and-revive)
<a id="and-once-somebody-has-dealt-with-it-from-anywhere"></a> [And once somebody has dealt with it from anywhere](././scheduler-input-failures-1.md#exhausted-runs)
<a id="and-once-the-blocker-is-gone-from-the-same-pane"></a> [And once the blocker is gone from the same pane](././scheduler-input-failures-1.md#blocked-runs)
<a id="blocked-and-dependencies-are-not-waivable"></a> [Blocked and dependencies are not waivable](././scheduler-focus-ownership-1.md#blocked-and-dependencies-are-not-waivable)
<a id="blocked-runs"></a> [Blocked runs](././scheduler-input-failures-1.md#blocked-runs)
<a id="briefing-panes-that-outlived-an-update"></a> [Briefing panes that outlived an update](././scheduler-recovery-reload-2.md#briefing-panes-that-outlived-an-update)
<a id="configuration"></a> [Configuration](././scheduler-configuration-zellij-1.md#configuration)
<a id="dead-workers"></a> [Dead workers](././scheduler-safety-resources-1.md#dead-workers)
<a id="exhausted-runs"></a> [Exhausted runs](././scheduler-input-failures-1.md#exhausted-runs)
<a id="focus-draining-one-epic-on-purpose"></a> [The drain list at tick time](././scheduler-focus-ownership-1.md#the-drain-list-at-tick-time)
<a id="from-inside-a-pane--blocks-until-answered"></a> [From inside a pane  blocks until answered](./scheduler-input-failures-1.md#human-input)
<a id="from-inside-a-pane-as-its-last-act-before-exiting-short"></a> [From inside a pane as its last act before exiting short](./scheduler-input-failures-1.md#exhausted-runs)
<a id="from-inside-a-pane-the-moment-it-discovers-the-dependency"></a> [From inside a pane the moment it discovers the dependency](./scheduler-input-failures-1.md#blocked-runs)
<a id="from-the-home-pane-answering-either-kind"></a> [From the home pane answering either kind](./scheduler-input-failures-1.md#human-input)
<a id="from-the-scheduler-on-its-own-behalf--this-is-what-a-block-actually-does"></a> [From the scheduler on its own behalf  this is what a block actually does](./scheduler-input-failures-1.md#blocked-runs)
<a id="guardrails"></a> [Guardrails](././scheduler-safety-resources-2.md#guardrails)
<a id="human-input"></a> [Human input](././scheduler-input-failures-1.md#human-input)
<a id="it-ends-itself"></a> [It ends itself](././scheduler-focus-ownership-1.md#it-ends-itself)
<a id="keep-worker-scratch-off-tmpfs"></a> [Keep worker scratch off tmpfs](././scheduler-safety-resources-3.md#keep-worker-scratch-off-tmpfs)
<a id="keeping-the-schedulers-own-context-small"></a> [Keeping the schedulers own context small](././scheduler-context-maintenance-1.md#keeping-the-schedulers-own-context-small)
<a id="l2-one-level-up-the-fleet-slice-and-its-derived-ceiling"></a> [Resource limits](././scheduler-safety-resources-2.md#resource-limits)
<a id="layout"></a> [Layout](././scheduler-configuration-zellij-3.md#layout)
<a id="no-auto-still-needs-a-human-per-bead"></a> [No auto still needs a human per bead](././scheduler-focus-ownership-1.md#no-auto-still-needs-a-human-per-bead)
<a id="one-conductor-many-fleets"></a> [The conductor](././scheduler-conductor.md)
<a id="pane-and-tab-titles"></a> [Pane and tab titles](././scheduler-pane-state-1.md#pane-and-tab-titles)
<a id="permissions-the-auto-label-is-the-grant"></a> [Permissions and guardrails](././scheduler-safety-resources-2.md#guardrails)
<a id="prerequisites-written-only-in-prose"></a> [Prerequisites written only in prose](././scheduler-lifecycle-selection.md#prerequisites-written-only-in-prose)
<a id="priority-stack-ranks-the-queue"></a> [Priority stack ranks the queue](././scheduler-lifecycle-selection.md#priority-stack-ranks-the-queue)
<a id="reaping"></a> [Reaping](././scheduler-safety-resources-4.md#reaping)
<a id="refreshing-live-checkouts"></a> [Refreshing live checkouts](././scheduler-checkout-refresh.md#refreshing-live-checkouts)
<a id="reloading-its-own-code"></a> [Reloading its own code](././scheduler-recovery-reload-2.md#reloading-its-own-code)
<a id="resetting-the-supervisors-pane"></a> [Resetting the supervisors pane](././scheduler-context-maintenance-1.md#resetting-the-supervisors-pane)
<a id="resource-limits"></a> [Resource limits](././scheduler-safety-resources-2.md#resource-limits)
<a id="run-ownership"></a> [Run ownership](././scheduler-focus-ownership-2.md#run-ownership)
<a id="stalled-panes"></a> [Stalled panes](././scheduler-input-failures-2.md#stalled-panes)
<a id="state-and-why-recovery-is-free"></a> [State and why recovery is free](././scheduler-pane-state-1.md#state-and-why-recovery-is-free)
<a id="telling-a-restart-that-took-from-one-that-did-not"></a> [Telling a restart that took from one that did not](././scheduler-recovery-reload-2.md#telling-a-restart-that-took-from-one-that-did-not)
<a id="the-bead-close-checkpoint"></a> [The bead close checkpoint](././scheduler-context-maintenance-1.md#the-bead-close-checkpoint)
<a id="the-host-prerequisite-for-l2"></a> [The host prerequisite for l2](././scheduler-safety-resources-3.md#the-host-prerequisite-for-l2)
<a id="the-run-lifecycle"></a> [The run lifecycle](././scheduler-lifecycle-selection.md#the-run-lifecycle)
<a id="the-subtree-comes-from-the-tracker-not-from-bd-ready"></a> [The subtree comes from the tracker not from bd ready](././scheduler-focus-ownership-1.md#the-subtree-comes-from-the-tracker-not-from-bd-ready)
<a id="usage-throttle"></a> [Usage throttle](././scheduler-usage-throttle.md#usage-throttle)
<a id="wedged-panes"></a> [Wedged panes](././scheduler-input-failures-3.md#wedged-panes)
<a id="what-this-can-and-cannot-tell-apart"></a> [What this can and cannot tell apart](././scheduler-input-failures-2.md#what-this-can-and-cannot-tell-apart)
<a id="when-a-tick-throws"></a> [When a tick throws](././scheduler-pane-state-2.md#when-a-tick-throws)
<a id="when-the-instructions-change"></a> [When the instructions change](././scheduler-context-maintenance-2.md#when-the-instructions-change)
<a id="why-l2-ships-off-by-default"></a> [Why l2 ships off by default](././scheduler-safety-resources-3.md#why-l2-ships-off-by-default)
<a id="zellij-specifics"></a> [Zellij specifics](././scheduler-configuration-zellij-2.md#zellij-specifics)
