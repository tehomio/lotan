# Design: Rebrand to Lotan (`rebrand-to-lotan`)

## Architectural Overview & Route Comparison

The rebrand touches every external contract simultaneously (CLI binaries, release tags, self-updater, gRPC proto, HTTP auth cookies, home/XDG state, repo config, embedded payload, telemetry metrics/attributes, harness extension, runtime mux/git labels, CI endpoints, and OpenSpec realm) under a strict invariant from `lotan-8vc`: **`tevel` never breaks and runs a released binary throughout.**

### Route Trade-Off Analysis

| Aspect | Chosen Route | Rejected Alternative(s) | Why Chosen Wins |
|---|---|---|---|
| **Phase 1 release staging** | **Split Phase 1A (Expand Engine + Bridge `shachar/0.7.x`) -> Phase 1B (Canonical `.lotan/` Assets + `v0.8.0`)** | *Single-shot Expand:* rename `.shachar/` -> `.lotan/` inside bridge `shachar/0.7.x`; OR *Dual-ship* both `.shachar/` and `.lotan/` in `payload.tar.gz`. | Decouples self-updater bridge (which `tevel` takes automatically as `shachar`) from repo asset renames. Dual-shipping doubles every skill/formula and causes duplicate `bd` formula and Pi skill collisions. *When rejected route would win:* if `tevel` had zero auto-reconcile or was shut down for an offline cutover. |
| **gRPC dual-service serving** | **Single generated `internal/hubpb` (`proto/lotan/hub/v1`) + 20-line `grpc.ServiceDesc` wire alias (`shachar.hub.v1.HubService`) while keeping `proto/shachar/hub/v1/` on disk during Expand** | *Separate Go package `internal/hubpblegacy`* with marshal/unmarshal shim; OR *Hard flag-day swap* to `lotan.hub.v1`. | Proto3 wire encoding omits package names; only the HTTP/2 `:path` differs. Sharing `hubpb` types avoids duplicate generated structs and zero-copies every stream frame while keeping `buf lint`/`buf breaking` clean until Phase 3. *When rejected route would win:* if message field numbers diverged between `shachar.hub.v1` and `lotan.hub.v1`. |
| **Telemetry namespace cutover** | **Config toggle `[telemetry] namespace = "tevel" \| "lotan"` (default `"tevel"` in Expand, propagated via `LOTAN_TELEMETRY_NAMESPACE` to Lotan TS extension), dropped cleanly in Contract (`v0.9.0`) after operator removes the temporary home-local key** | *Dual-emit* every metric/span under both `tevel.*` and `lotan.*`; OR *Relabel in OTel Collector/Mimir* only. | Dual-emitting doubles cardinality and ingestion cost; Collector relabeling doesn't update `PI_SUBAGENT_EXTENSION_BINDINGS`, local logs, or non-homelab users. Putting `namespace = "lotan"` in `tevel`'s home-local `~/.lotan/config.toml` during Phase 2 and removing that single line at `v0.9.0` upgrade avoids config-load breakage and leaves zero `namespace` baggage at M12. |
| **Home directory migration (`O_NOFOLLOW`)** | **Read-only dual-lookup in `fspath.ActivePrivateRoot()` (`~/.lotan/` > `~/.shachar/`) + explicit journaled `lotan migrate-home` reusing `internal/statemigration` primitives** | *Symlink `~/.shachar -> ~/.lotan`*; OR *Silent auto-move on first `lotan` invocation*. | `internal/fspath/private_path.go:64` enforces `O_NOFOLLOW` on every component, so symlinks fail closed. Silent auto-move races with running loops and hub servers; `lotan migrate-home` proves every flock is free before moving. |

### Load-Bearing Assumptions

1. **`tevel` upgrades strictly along the release chain `0.7.0` -> `shachar/0.7.x` -> `v0.8.0` -> `v0.9.0`** (never skipping `shachar/0.7.x`, since `0.7.0` cannot read `v*` tags or `lotan-*` assets).
2. **`tevel`'s `lotan-trusted` runners can reach `registry.tehom.io` and `https://vault.prod.tehom.io`** with matching Vault OIDC JWT audience before Task `3.1` merges (enforced by Checkpoint `2.3`).
3. **No external consumer outside `tevel` relies on `shachar.hub.v1`, `tevel.*` metrics, or `shachar/*` tags** once Phase 2 completes (repo is still private until M12 `lotan-8vc.2`).
4. **Journal events (`run.claimed`, `run.spawned`, `worker.phase`, etc.) and OTel standard `gen_ai.*` conventions are already brand-neutral** and require no migration.

---

## Phase 1: Expand & Bridge Release

Phase 1 ships two releases:
- **Phase 1A -> Bridge Release `shachar/0.7.x`:** Dual-capable engine + canonical `cmd/lotan` & `cmd/lotan-server` + bridge self-updater. Committed `.shachar/`, `.agents/scheduler.toml`, and all defaults remain unchanged so `tevel` takes `shachar/0.7.x` with zero churn.
- **Phase 1B -> Cutover Release `v0.8.0`:** Canonical `.lotan/` asset tree, `lotan-*` skills/workflows/formulas, `.agents/lotan.toml`, `lotan.*/v1` JSON schemas, `v*` release pipeline, and non-CI `rinn.io` docs/test cleanup, while retaining **all** Expand backward-compatibility aliases so `tevel` migrates incrementally in Phase 2.

---

### 1.1 Binaries, Release Tags, Self-Updater & `hubversion`

#### Entrypoints (`cmd/lotan/`, `cmd/lotan-server/`, `cmd/shachar/`, `cmd/shachar-server/`)
- Move implementation of CLI and hub server into `cmd/lotan/` and `cmd/lotan-server/` (or shared `internal/cli` / `internal/hubcmd` called by thin `main()` packages).
- During Expand, `cmd/shachar/` and `cmd/shachar-server/` stay buildable as thin aliases delegating to the same entrypoints.
- `internal/config/types.go:61`: change `const Program = "lotan"` in Phase 1B (`v0.8.0`), keeping `Program = "shachar"` in Bridge `0.7.x` (or derive CLI display name from `filepath.Base(os.Args[0])` normalized to `"shachar"` | `"lotan"`, defaulting to `"lotan"`, so `shachar` invokes cleanly in 1A without breaking stdout/golden expectations).
- Keep CLI stdout/JSON completely clean of deprecation notices; emit legacy-path warnings only on stderr (at most once per process) when a legacy path (`~/.shachar/`, `.agents/scheduler.toml`) is actually fallen back to.

#### `internal/hubversion/version.go`
- Currently `releaseRE` (`internal/hubversion/version.go:34`) matches `^([0-9]+)\.([0-9]+)\.([0-9]+)(-nightly\.([0-9]{14})(\.[0-9a-f]{7})?)?$` and rejects a leading `v`.
- **Expand:** `parse(v string)` normalizes `strings.TrimPrefix(v, "v")` before matching `releaseRE`. `Compare("v0.8.0", "0.8.0")` returns `(0, true)` and `Admits("0.8.0", "v0.8.0")` returns `true`. `internal/hubversion/min_version` stays `"0.0.0"` throughout Expand.
- Release builds continue stamping bare semver (`-ldflags "-X main.version=0.8.0"`) by stripping `refs/tags/v` (or `refs/tags/shachar/`) in `lotan_release_derive_version`, so `--version` prints `0.8.0` and `shachar_release_build_linux` / `build_darwin` self-checks remain exact.

#### Self-Updater Bridge (`internal/update/`)
- **Current anchors:** `internal/update/release.go:33` (`TagPrefix = "shachar/"`), `:44` (`AssetName`), `:50` (`ServerAssetName`), `:55` (`ServerBinary = "shachar-server"`), `internal/update/update.go:209` (`.shachar-update-`), `internal/update/record.go:73,79` (`$XDG_STATE_HOME/shachar/reconciled`).
- **Phase 1A (Bridge `shachar/0.7.x`):**
  - `release.go`: `NewestIn` parses BOTH `"v"`-prefixed tags (`v0.8.0`, `v0.8.1-nightly.<stamp>.<sha7>`) AND legacy `"shachar/"`-prefixed tags (`shachar/0.7.1`), storing the winning release's exact `Tag` alongside its parsed `Version` (`ResolvedRelease{Tag string, Version Version}`). Semver precedence compares `Version` directly (`0.8.0 > 0.7.1`).
  - `download(r, rel ResolvedRelease, dir)`:
    - If `strings.HasPrefix(rel.Tag, "v")`: downloads `lotan-<ver>-<goos>-<goarch>` and `lotan-server-<ver>-<goos>-<goarch>` plus `.sha256` sidecars.
    - If `strings.HasPrefix(rel.Tag, "shachar/")`: downloads `shachar-<ver>-<goos>-<goarch>` and `shachar-server-<ver>-<goos>-<goarch>` plus `.sha256` sidecars.
  - `update.go`: temp dir `.lotan-update-` (falls back cleanly; same parent dir as `exe`). When upgrading a running `shachar` binary to a `v*` (`lotan-*`) release:
    1. Verifies checksums and runs `--version` probe on `lotan` and `lotan-server` candidates.
    2. Atomically installs `lotan` and `lotan-server` into `filepath.Dir(exe)` (`0755`).
    3. Also atomically replaces the running `exe` (`shachar`) with the verified `lotan` binary bytes (and `shachar-server` if already present beside `exe`) so an active `shachar loop` reload (`syscall.Exec`) succeeds without ENOENT while leaving canonical `lotan` + `lotan-server` ready for operator cutover.
  - `record.go`: `reconcileDir` checks `$XDG_STATE_HOME/lotan/reconciled` first, falling back to `$XDG_STATE_HOME/shachar/reconciled` for reads; writes to `$XDG_STATE_HOME/lotan/reconciled` once `~/.lotan` or `lotan` is active, else `shachar/reconciled`. `assetTransitionIncomplete` (`record.go:280`) recognizes BOTH `.lotan/harness/pi/extensions/lotan/index.js` and `.shachar/harness/pi/extensions/lotan/index.js` during Expand.
- **Bridge release CI (`.config/mise/scripts/shachar-release.sh`, `.github/workflows/release.yml`):**
  - Phase 1A (`shachar/0.7.x`): `release.yml` continues triggering on `shachar/*`, builds all 4 binaries (`shachar`, `shachar-server`, `lotan`, `lotan-server`), and widens `upload-artifact` (`dist/{shachar,lotan}-*`) and attestation globs so `0.7.0` self-updates cleanly to `shachar/0.7.x`.
  - Phase 1B (`v0.8.0+`):
    - `release-please-config.json`: `"include-component-in-tag": false`, `"include-v-in-tag": true`, remove `"component": "shachar"` and `"tag-separator": "/"`.
    - `.config/mise/scripts/lotan-nightly-tag.sh` (renamed from `shachar-nightly-tag.sh`): matches `refs/tags/v*` (`^refs/tags/v[0-9]+\.[0-9]+\.[0-9]+(-nightly\.[0-9]{14}\.[0-9a-f]{7})?$`), cuts `v<next>-nightly.<stamp>.<sha7>`, updates watched pathspec from `.shachar` to `.lotan`.
    - `.github/workflows/release.yml`, `.config/mise/scripts/lotan-release.sh`, `.config/mise/scripts/lotan-server-image.sh` (renamed from `shachar-server-image.sh`, with `cmd/shachar-server/Dockerfile` moved to `cmd/lotan-server/Dockerfile`), `.config/mise/scripts/nightly_rollback.py`, `.config/mise/scripts/release_prune.py`, and `.config/mise/scripts/release-rehydrate.sh`: all updated in Task `1.8` to handle `refs/tags/v*` and `lotan-server-<ver>-linux-amd64` (retaining `shachar/*` compatibility where needed during Expand and keeping `registry.rinn.io` / `vault.prod.rinn.io` until Checkpoint `2.3` clears Task `3.1`). Artifact name `lotan-dist`.

---

### 1.2 Proto, Hub gRPC/HTTP Auth, Machine ID & Dashboard UI

- **Proto (`proto/lotan/hub/v1/{hub,http}.proto`):**
  - Duplicate `proto/shachar/hub/v1/{hub,http}.proto` into `proto/lotan/hub/v1/{hub,http}.proto` with `package lotan.hub.v1;` and `option go_package = "github.com/tehomio/lotan/internal/hubpb;hubpb";`.
  - Update `internal/hubpb/doc.go:11` to `buf generate --template internal/hubpb/buf.gen.yaml --path proto/lotan/hub/v1`.
  - Keep `proto/shachar/hub/v1/` unmodified on disk during Expand so `buf lint` and `buf breaking` (`WIRE_JSON` in `buf.yaml`) pass cleanly.
- **Dual-service gRPC server (`internal/hubserver/legacy_grpc.go`, `internal/hubserver/http.go:128`):**
  - Register `hubpb.RegisterHubServiceServer(gs, svc)` (`/lotan.hub.v1.HubService/{Register,Connect}`).
  - Also register `legacyHubServiceDesc` (`ServiceName: "shachar.hub.v1.HubService"`) backed by the exact same `svc` and `hubpb` message types, passing `"/shachar.hub.v1.HubService/Register"` and `"/shachar.hub.v1.HubService/Connect"` through `auth.unary` / `auth.stream`. Zero duplicate protobuf code, zero extra serialization.
- **Dual-service gRPC client (`internal/hubclient/client.go:110`):**
  - Dial `hubpb.NewHubServiceClient(cc)` (`lotan.hub.v1.HubService`).
  - If `Register` returns `codes.Unimplemented`, fall back once on that connection to a thin legacy client invoking `/shachar.hub.v1.HubService/Register` and `/shachar.hub.v1.HubService/Connect` with identical `hubpb` payloads.
  - Result: full 2x2 compatibility matrix (`shachar` <-> `lotan-server`, `lotan` <-> `shachar-server`, `lotan` <-> `lotan-server`).
- **Hub HTTP Session Cookie (`internal/hubserver/auth.go:32,42,248,312,321`):**
  - Expand: `SessionCookie = "lotan_session"`, `sessionLabel = "lotan_session/v1"`. `POST /api/v1/auth/session` sets `lotan_session`. `httpOK` accepts `lotan_session` (HMAC with `lotan_session/v1`) OR legacy `shachar_session` (HMAC with `shachar_session/v1`). `DELETE /api/v1/auth/session` clears both cookies (`MaxAge: -1`).
- **Hub Machine ID (`internal/hubclient/autostart.go:193`):**
  - Keep `sha256("shachar-hub\x00" + raw)` during Expand so rolling `tevel` upgrades do not create transient duplicate client rows on a running hub; flip to `sha256("lotan-hub\x00" + raw)` in Phase 3 (Contract) when `lotan-server` restarts with bumped `min_version`.
- **Hub AutoStart (`internal/hubclient/autostart.go:20,76-96`):**
  - `ServerBinary = "lotan-server"`; `s.find()` checks `lotan-server` beside `os.Executable()` / PATH first, falling back to `shachar-server` during Expand. Lock/log paths resolve under `fspath.ActivePrivateRoot()` (`hub-server.lock`, `hub-server.log`).
- **Hub UI (`internal/hubui/web/`, `internal/hubserver/http.go:237-241`):**
  - Update `index.html:6`, `src/App.tsx:33`, `src/components/AuthGate.tsx:57-60`, `src/screens/Overview.tsx:121`, `src/screens/Terminals.tsx:150`, and `hubserver/http.go` `placeholderUI` from `shachar hub` / `~/.shachar/server.token` / `shachar-server` / `shachar loops` to `lotan hub` / `~/.lotan/server.token` / `lotan-server` / `lotan loops`.

---

### 1.3 Home & XDG State Dual-Lookup + `lotan migrate-home`

#### Private Home Dual-Lookup (`internal/fspath/private_path.go`, `internal/config/layout.go`)
- `internal/fspath/private_path.go:16`:
  ```go
  const (
      AppDirName       = ".lotan"
      LegacyAppDirName = ".shachar"
  )
  ```
- New read-only `fspath.ActivePrivateRoot() (path string, legacy bool, err error)`:
  1. Resolve canonical home via `ExpandUser("~")` + `ResolvePrefix`.
  2. `os.Lstat(<home>/.lotan)`: if it exists (or any error other than `ENOENT`), return `(<home>/.lotan, false, nil)`.
  3. `os.Lstat(<home>/.shachar)`: if it exists, return `(<home>/.shachar, true, nil)`.
  4. Otherwise (fresh machine): return `(<home>/.lotan, false, nil)`.
- `splitPrivate(path)` accepts paths rooted under `<home>/.lotan` OR `<home>/.shachar`, applying identical `O_NOFOLLOW`, owner-UID, and `0700`/`0600` mode enforcement to both.
- `config.ResolveLayout` (`internal/config/layout.go:122`) uses `fspath.ActivePrivateRoot()`. When `legacy == true`, emits at most one stderr warning per process via `sync.Once`:
  `lotan: warning: using legacy ~/.shachar; run 'lotan migrate-home' to move to ~/.lotan`
- When BOTH `~/.lotan` and `~/.shachar` exist, `ActivePrivateRoot` uses `~/.lotan` exclusively (never cross-reads `~/.shachar`), and `lotan verify` / `lotan status` prints an informational advisory noting the leftover `~/.shachar` directory.
- `config.DefaultServerTokenFile` (`internal/config/server.go:24`): resolves dynamically from active root (`~/.lotan/server.token`, or `~/.shachar/server.token` while legacy home is active).
- All home-scoped consumers (`internal/assetroots/roots.go`, `internal/tiers/load.go`, `internal/lifecycleconfig/resolve.go`, `internal/pricing/price.go`, `internal/overlay/layers.go`, `internal/config/telemetry.go`) flow through `fspath.ActivePrivateRoot()` / `config.Layout` so user-global `config.toml`, `tiers.toml`, `lifecycle.toml`, `prices.toml`, `overlay/`, `user-assets/`, `usage.{json,lock,writer}`, `server.token`, and `repos/<key>/` move together consistently.

#### XDG Dual-Lookup (`internal/telemetry/otlpfile.go`, `locallog.go`, `internal/update/record.go`, `.shachar/harness/lotan/`)
- **Config (`otlpfile.go:122,137`):** Prefer `$XDG_CONFIG_HOME/lotan/otlp.env` (else `~/.config/lotan/otlp.env`); if `ENOENT`, fall back to `.../shachar/otlp.env`. `WriteOTLPFile` writes to the `lotan` path unless legacy home is active and `lotan/otlp.env` does not exist.
- **Telemetry local log (`locallog.go:130,145`):** Prefer `$XDG_STATE_HOME/lotan/telemetry` (else `~/.local/state/lotan/telemetry`); fall back to `.../shachar/telemetry` only while legacy home is active and `lotan/telemetry` does not exist.
- **Update reconcile record (`record.go:73,79`):** Read `$XDG_STATE_HOME/lotan/reconciled`, fallback `.../shachar/reconciled`.
- **Lotan TS extension (`.shachar/harness/lotan/src/read-snapshot.ts:21`, `otlpfile.ts`, `locallog.ts`):** Try `open(join(home, '.lotan'), O_RDONLY|O_DIRECTORY|O_NOFOLLOW)` first; on `ENOENT` fall back to `.shachar`. Same dual-lookup for XDG `otlp.env` and `telemetry/`.

#### Transactional `lotan migrate-home` (`internal/homemigration/`, `cmd/lotan/migrate_home_cmd.go`)
Reuses the exact safety architecture of `internal/statemigration/` (`fsx.go`, `noreplace_linux.go`, `noreplace_other.go`, `tree.go`):
- **Scope:** Moves all three user-scoped trees in one journaled transaction (skipping any absent XDG tree cleanly):
  1. `~/.shachar` -> `~/.lotan`
  2. `$XDG_CONFIG_HOME/shachar` (or `~/.config/shachar`) -> `$XDG_CONFIG_HOME/lotan`
  3. `$XDG_STATE_HOME/shachar` (or `~/.local/state/shachar`) -> `$XDG_STATE_HOME/lotan`
- **CLI flags:**
  - `lotan migrate-home` (default: read-only dry-run preview; `--json` emits `lotan.migrate-home/v1`).
  - `lotan migrate-home --apply` (executes transaction).
  - `lotan migrate-home --rollback` (restores originals from recovery backup).
- **Preconditions (all verified BEFORE any mutation, and re-verified under lock):**
  1. `O_NOFOLLOW` + owner-UID + mode validation on every source, destination parent, and walked entry; any symlink anywhere refuses with `ErrUnsafePrivatePath`.
  2. Refuses if `~/.lotan` (or target XDG `lotan` dir) already exists, unless resuming/rolling back a valid migration journal.
  3. **Live-process lock check:** Acquires non-blocking exclusive `flock(LOCK_EX|LOCK_NB)` on `~/.shachar/usage.lock`, `~/.shachar/hub-server.lock`, and every `~/.shachar/repos/*/state/scheduler.lock` (and `dirs/*/state/scheduler.lock`). If ANY lock is held, refuses immediately naming the active lock path(s) and instructing the operator to stop every running loop and hub server first.
  4. **Same-filesystem check** per tree pair (guarantees atomic rename without cross-device partial copies).
- **Transaction state machine:**
  - Journal stored outside `~/.shachar` at `$XDG_STATE_HOME/lotan-home-migration.json` (else `~/.local/state/lotan-home-migration.json`, `0600`, `O_NOFOLLOW`) so it survives moving `~/.shachar`.
  - States: `intent -> staged -> originals-held -> committed`.
  - Staging copies each tree with `0700`/`0600` preservation into a sibling `.lotan-migrate-stage-<ts>` dir; inside any staged `otlp.env`, deterministically rewrites `SHACHAR_TELEMETRY_*` keys to `LOTAN_TELEMETRY_*` (never logging values). Scans staged `config.toml` files for literal `~/.shachar` strings and emits non-fatal path warnings (never mutates user TOML).
  - Originals are moved via `renameat2(RENAME_NOREPLACE)` (Linux) / atomic rename to `~/.shachar.pre-lotan-backup-<ts>` (mode `0700`) and equivalent XDG `.pre-lotan-backup-<ts>` paths; staged trees are promoted to `~/.lotan` / XDG `lotan` via `RENAME_NOREPLACE`.
  - Rollback (`rollback-intent -> new-tree-parked -> rolled-back`) parks `~/.lotan` under `~/.lotan.rolled-back-<ts>` and restores `~/.shachar` from the recorded backup path.

---

### 1.4 Repo Policy (`.agents/lotan.toml`), Core Assets (`.lotan/`), Skills, Formulas & Markers

#### `.agents/lotan.toml` Dual-Lookup (`internal/config/types.go:41`, `load.go:108`, `layout.go:441`, `tracker_identity.go`, `internal/reload/`)
- Define `NeutralConfigRelPath = ".agents/lotan.toml"` and `LegacyNeutralConfigRelPath = ".agents/scheduler.toml"`.
- Shared helper `config.ResolvePolicyPath(repoRoot string) (relPath string, legacy bool, err error)`:
  - `os.Lstat` both `.agents/lotan.toml` and `.agents/scheduler.toml`.
  - **Both exist:** return explicit error: `refusing ambiguous committed config: both .agents/lotan.toml and .agents/scheduler.toml exist; remove .agents/scheduler.toml`.
  - **Only `.agents/lotan.toml` exists:** return `(".agents/lotan.toml", false, nil)`.
  - **Only `.agents/scheduler.toml` exists:** return `(".agents/scheduler.toml", true, nil)` and emit one-time stderr warning.
  - **Neither exists:** return `(".agents/lotan.toml", false, nil)`.
- Every caller (`config.Load`, `config.ReadCommittedTracker`, `config.ResolveTelemetryPolicy`, `internal/tracker`, `internal/reload`) uses `ResolvePolicyPath`. `lotan init` creates `.agents/lotan.toml`.

#### `.lotan/` Core Root, `lotan-*` Skills/Formulas & Adapter Markers
- **Phase 1A (Engine Dual-Support; `.shachar/` stays in repo for Bridge `0.7.x`):**
  - `internal/assetroots/roots.go`, `internal/config/tiers.go`, and `internal/tiers/{tiers,agy}.go`: detect `.lotan/` first, fall back to `.shachar/` (refusing if a checkout contains both `.lotan/` and `.shachar/`).
  - `internal/payload/archive/archive.go:77`: add `IsCoreFormula(base string) bool` matching `lotan-`, `mol-lotan-`, `shachar-`, and `mol-shachar-` (keep `IsShacharFormula` as thin deprecated alias during Expand).
  - `internal/adapters/render.go:33,112`:
    - `GeneratedMarker = "<!-- generated by lotan-harness-adapters; do not edit -->"` (Phase 1B) / `LegacyGeneratedMarker = "<!-- generated by tevel-harness-adapters; do not edit -->"`.
    - Helper `adapters.HasGeneratedMarker(content []byte) bool` matches BOTH markers; `.agents/agents.json` accepts BOTH `"_lotan"` and `"_shachar"`.
  - `internal/overlay/overlay.go:34` & `internal/payload/archive/materialised.go:37`: `OverlaySourceMarker = "# lotan-overlay-source: "` + `LegacyOverlaySourceMarker = "# shachar-overlay-source: "`; `materialised.go` trims whichever marker prefix matched (avoiding constant-length slicing corruption between 24-byte and 26-byte prefixes); composition markers (`internal/adapters/overlay.go:280`) recognize BOTH `<!-- lotan-overlay-{append,override}: ... -->` and legacy `<!-- shachar-overlay-{append,override}: ... -->`.
  - `internal/install/{reconcile.go,verify_adapters.go,legacy_personas.go,harness.go,legacy_lotan.go,overlay_formulas.go}`:
    - `carriesMarker` (`reconcile.go:480`) and `markerBelow` (`verify_adapters.go:136`) use `adapters.HasGeneratedMarker`.
    - `scanBefore` (`reconcile.go:309-329`) recognizes an existing `.shachar/` install during Expand so upgrading a `.shachar/` repo to `v0.8.0` via `lotan update --assets-only` proceeds rather than returning `Installed: false`.
    - `install.Reconcile` explicitly removes (under `O_NOFOLLOW`) obsolete generated `shachar-*` adapter files (carrying `LegacyGeneratedMarker`), `agy-shachar-research.md`, and obsolete core `shachar-*`/`mol-shachar-*` formulas when the active payload ships `lotan-*`.
    - `harness.go` (`privateResourcesPrefix`, `harnessPrefixes`) and `legacy_lotan.go` (`lotanPrefix`) recognize BOTH `.lotan/` and `.shachar/` prefixes during Expand so harness bundles install into the right user harness roots and honor `lockLotanDestination`.
- **Phase 1B (Canonical Asset Rename & `v0.8.0`):**
  - `git mv .shachar .lotan`; update `internal/payload/archive/archive.go:31-45` (`Roots`) and `.config/mise/conf.d/{go,harness-adapters}.toml`.
  - Rename all 25 skills `.lotan/skills/shachar-*.md` -> `lotan-*.md` (plus subdir `shachar-scheduler/` -> `lotan-scheduler/`), workflow `shachar-build.md` -> `lotan-build.md`, 5 formulas `.beads/formulas/{shachar,mol-shachar}-*.formula.toml` -> `{lotan,mol-lotan}-*.formula.toml`, and delete the 10 obsolete bare-name `AliasFormulas` (`archive.go:55-66`).
  - Rename `agy-shachar-research.md` -> `agy-lotan-research.md`; update `adapters.UserScopeSkills` (`internal/adapters/skill.go:27`) to `lotan-*`; update `.lotan/adapters/adapter.toml` (`[targets.agy] personas = ".lotan/agy-agents/agy-{name}.md"`).
  - Re-render all adapters (`mise run go:adapters:render`) with `GeneratedMarker` and `"_lotan"` (`tehomio/lotan` itself commits `.agents/lifecycle.toml` rather than `.agents/scheduler.toml`; consumer repos such as `tevel` move `.agents/scheduler.toml` -> `.agents/lotan.toml` in Phase 2).
  - Update `GrantsSentence`, `GrantsGateTail`, `ResearchGrantsSentence` (`internal/config/types.go:100-142`) to reference `` `lotan ask` `` and `$LOTAN_REPO`.

---

### 1.5 Telemetry `[telemetry] namespace = "tevel" | "lotan"` (Go + TS Harness Extension)

- **Configuration (`internal/config/telemetry.go:42,680-730`) & CLI wiring (`cmd/lotan/main.go`):**
  - Add `Namespace string \`toml:"namespace"\`` (committable, local overrides committed; valid values `""` -> `"tevel"`, `"tevel"`, `"lotan"`; any other value refused naming `telemetry.namespace`).
  - `config.ResolveTelemetryPolicy` resolves and validates effective `[telemetry] namespace` alongside `enabled` across layers.
  - `cmd/lotan/main.go` (and `cmd/shachar/main.go` wrapper) passes `o.Namespace = policy.Namespace` and `o.ServiceName = ""` into `telemetry.Options` (removing the hardcoded `telemetryServiceName = "shachar"` override) so `telemetry.Install` selects `service.name` (`"shachar"` vs `"lotan"`) from `Namespace` unless `OTEL_SERVICE_NAME` is explicitly set.
  - Default in Expand is `"tevel"` so `tevel` emits byte-identical metrics, attributes, and resource fields until Phase 2 migration.
- **Centralized Namespace Resolver (`internal/telemetry/namespace.go`, `.shachar/harness/lotan/src/attrs.ts`):**
  - `telemetry.Options.Namespace` (`"tevel"` | `"lotan"`, empty defaults to `"tevel"`).
  - `telemetry.NewSchema(ns string)` (Go) and `makeAttrs(ns)` (TS) resolve every key consistently:

| Surface | `namespace = "tevel"` (Expand default) | `namespace = "lotan"` (Phase 2 opt-in & Phase 3 sole mode) |
|---|---|---|
| `service.name` default | `"shachar"` | `"lotan"` |
| `service.namespace` | `"tevel"` | `"lotan"` |
| Version attribute (`meter.go`, `providers.go:400`) | `"tevel.shachar.version"` | `"lotan.version"` |
| All 76 other custom attributes (`attrs.go`, `attrs.ts`) | `"tevel.<suffix>"` | `"lotan.<suffix>"` |
| All 37 custom metrics (`runend.go`, `usage.go`, `session.go`, `attrs.ts`) | `"tevel.<metric>"` | `"lotan.<metric>"` |
| OTel standard semantic conventions (`gen_ai.*`, `service.*`, `outcome`) | Unchanged | Unchanged |
| `PI_SUBAGENT_EXTENSION_BINDINGS` key (`env.ts:8`, `attrs.ts:6`) | `"tevel-telemetry/1"` (`shachar_version`) | `"lotan-telemetry/1"` (`lotan_version`) — reader accepts BOTH during Expand |
| Temp sink dir (`userdir.ts:12`) | `<tmp>/tevel-telemetry-<uid>` | `<tmp>/lotan-telemetry-<uid>` |
| `otlp.env` file-only keys (`otlpfile.go`, `userfile.go`, `otlpfile.ts`) | Reads BOTH `LOTAN_TELEMETRY_*` and `SHACHAR_TELEMETRY_*` (duplicate if both set for same key); `RenderOTLPFile` writes `SHACHAR_TELEMETRY_*` when `ns == "tevel"`, `LOTAN_TELEMETRY_*` when `ns == "lotan"` (plus `LOTAN_TELEMETRY_NAMESPACE=lotan`) | `LOTAN_TELEMETRY_*` only (Contract) |
| Worker propagation (`workerenv.go`) | Exports `LOTAN_TELEMETRY_NAMESPACE=<ns>` (plus `LOTAN_OTLP_CONFIG_FILE` and `SHACHAR_OTLP_CONFIG_FILE` when repo `otlp.env` set) | `LOTAN_OTLP_CONFIG_FILE` only (Contract; `LOTAN_TELEMETRY_NAMESPACE` removed) |
| Harness version lookup (`lookups.ts:61`, `manual-journal.ts:253`) | `findOnPath("lotan", env) ?? findOnPath("shachar", env)` | `findOnPath("lotan", env)` only (Contract) |
| External subagent prefix (`subagents.ts:36`) | `"lotan-agy-"` (accepting `"shachar-agy-"` fallback) | `"lotan-agy-"` only (Contract) |

---

### 1.6 Environment Variable Dual-Read / Dual-Export Table

During Expand, **inbound readers** prefer `LOTAN_*` over legacy `TEVEL_*` / `SHACHAR_*` (if both are set, `LOTAN_*` wins); **outbound worker/hook exporters** emit BOTH canonical `LOTAN_*` and legacy names so existing scripts and panes keep working. `internal/worker/env_scrub.go:19` adds `"LOTAN_CA_BUNDLE"` beside `"SHACHAR_CA_BUNDLE"`.

| Legacy Var | Canonical Var | Direction | Expand Contract |
|---|---|---|---|
| `TEVEL_SCHEDULER_CONFIG` | `LOTAN_CONFIG` | Inbound | Dual-read (`LOTAN_CONFIG` wins) |
| `TEVEL_SCHEDULER_WORKER_CMD` | `LOTAN_WORKER_CMD` | Inbound | Dual-read |
| `TEVEL_SCHEDULER_STATE_DIR` | `LOTAN_STATE_DIR` | Inbound | Dual-read |
| `TEVEL_SCHEDULER_MULTIPLEXER` | `LOTAN_MULTIPLEXER` | Inbound | Dual-read |
| `TEVEL_SCHEDULER_SESSION` | `LOTAN_SESSION` | Inbound | Dual-read |
| `TEVEL_SCHEDULER_REPO` | `LOTAN_REPO` | Bidirectional | Dual-export + dual-read |
| `TEVEL_SCHEDULER_RUN` | `LOTAN_RUN` | Bidirectional | Dual-export + dual-read |
| `TEVEL_SCHEDULER_SPAWN` | `LOTAN_SPAWN` | Bidirectional | Dual-export + dual-read |
| `TEVEL_SCHEDULER_JOURNAL` | `LOTAN_JOURNAL` | Bidirectional | Dual-export + dual-read |
| `TEVEL_SCHEDULER_COMPACT_NONCE` / `TEVEL_COMPACT_NONCE` | `LOTAN_COMPACT_NONCE` | Bidirectional | Dual-export + dual-read |
| `TEVEL_SCHEDULER_USAGE_FILE` | `LOTAN_USAGE_FILE` | Inbound | Dual-read |
| `TEVEL_AGENT_PERSONA` | `LOTAN_AGENT_PERSONA` | Bidirectional | Dual-export + dual-read |
| `TEVEL_TELEMETRY_POSITION_FILE` | `LOTAN_TELEMETRY_POSITION_FILE` | Inbound | Dual-read |
| `TEVEL_TELEMETRY_TOOL_STUCK_SECONDS` | `LOTAN_TELEMETRY_TOOL_STUCK_SECONDS` | Inbound | Dual-read |
| `TEVEL_SHACHAR_BIN` | `LOTAN_BIN` | Inbound | Dual-read |
| `TEVEL_INIT_LOCAL_CONFIG` | `LOTAN_INIT_LOCAL_CONFIG` | Inbound | Dual-read |
| `SHACHAR_SPAWN_BUDGET_SECONDS` | `LOTAN_SPAWN_BUDGET_SECONDS` | Bidirectional | Dual-export + dual-read |
| `SHACHAR_PR_BASE_BRANCH`, `SHACHAR_DEFAULT_BRANCH` | `LOTAN_PR_BASE_BRANCH`, `LOTAN_DEFAULT_BRANCH` | Outbound | Dual-export |
| `SHACHAR_EPIC_ID`, `SHACHAR_EXTERNAL_REF` | `LOTAN_EPIC_ID`, `LOTAN_EXTERNAL_REF` | Outbound | Dual-export |
| `SHACHAR_STEALTH`, `SHACHAR_TRACKER_DIR`, `SHACHAR_ASSETS_ROOT`, `SHACHAR_RENDERED_ROOT`, `SHACHAR_OPENSPEC_ROOT` | `LOTAN_STEALTH`, `LOTAN_TRACKER_DIR`, `LOTAN_ASSETS_ROOT`, `LOTAN_RENDERED_ROOT`, `LOTAN_OPENSPEC_ROOT` | Outbound | Dual-export |
| `SHACHAR_OTLP_CONFIG_FILE` | `LOTAN_OTLP_CONFIG_FILE` | Bidirectional | Dual-export + dual-read |
| `SHACHAR_CA_BUNDLE` | `LOTAN_CA_BUNDLE` | Inbound | Dual-read + scrubbed baseline |
| `SHACHAR_GIT_{MERGE_STRATEGY,COMMIT_SIGNING,SIGNOFF,CO_AUTHORED_BY}` | `LOTAN_GIT_{MERGE_STRATEGY,COMMIT_SIGNING,SIGNOFF,CO_AUTHORED_BY}` | Outbound | Dual-export |
| `SHACHAR_HEADLESS_{PANE_ID,STATE_DIR}` | `LOTAN_HEADLESS_{PANE_ID,STATE_DIR}` | Bidirectional | Dual-export + dual-read |
| `SHACHAR_HUB` | `LOTAN_HUB` | Inbound | Dual-read |
| `SHACHAR_SERVER_{LISTEN,UI_DIR,STALE_AFTER,FORGET_AFTER,TOKEN_FILE}` | `LOTAN_SERVER_{LISTEN,UI_DIR,STALE_AFTER,FORGET_AFTER,TOKEN_FILE}` | Inbound | Dual-read |
| `SHACHAR_RELOAD_ALREADY_RESTARTED` | `LOTAN_RELOAD_ALREADY_RESTARTED` | Internal | Dual-export + dual-read |
| `SHACHAR_AGY_{TASK_V2,QUOTA_NOTICE}`, `SHACHAR_PI_AGY_{PERSONA,PERSONAS,PARENT_SESSION}` | `LOTAN_AGY_{TASK_V2,QUOTA_NOTICE}`, `LOTAN_PI_AGY_{PERSONA,PERSONAS,PARENT_SESSION}` | Inbound | Dual-read |
| `SHACHAR_{PR_NUMBER,PR_URL,MERGE_SHA}` | `LOTAN_{PR_NUMBER,PR_URL,MERGE_SHA}` | Outbound | Dual-export |
| `SHACHAR_TELEMETRY_{DISABLED,SIGNALS_OFF,RESOURCE_ATTRIBUTES,RESOURCE_ATTRIBUTES_ADD,LOCAL_LOG_MAX_BYTES}` | `LOTAN_TELEMETRY_{DISABLED,SIGNALS_OFF,RESOURCE_ATTRIBUTES,RESOURCE_ATTRIBUTES_ADD,LOCAL_LOG_MAX_BYTES}` | File-only (`otlp.env`) | Dual-read (duplicate refusal if both spellings present); write per `namespace` |
| `SHACHAR_UPDATE_GOLDEN` | `LOTAN_UPDATE_GOLDEN` | Dev/test | Dual-read in Expand; `LOTAN_UPDATE_GOLDEN` in Contract |

---

### 1.7 JSON Document Schemas & Runtime OS / Mux / Git Labels

- **JSON document schemas (30+ constants):**
  - Phase 1A: readers in `internal/bench/`, `internal/skilleval/`, `internal/personaeval/`, `internal/contexteval/` accept BOTH `"lotan.*/v1"` and `"shachar.*/v1"`.
  - Phase 1B (`v0.8.0`): all emitters switch to `"lotan.*/v1"` (`lotan.drain.status/v1`, `lotan.notify/v1`, `lotan.import/v1`, `lotan.review-feedback/v1`, `lotan.standards.{status,check}/v1`, `lotan.{skill,persona,context}.{lint,audit,test,standards,eval.*}/v1`, `lotan.bench.{init,validate,plan,run,judgment,snapshot,report,compare}/v1`, `lotan.migrate-home/v1`). Committed snapshots in `.agents/benchmarks/golden/` update to `"lotan.bench.snapshot/v1"`.
- **Runtime OS / Mux / Git labels:**
  - `hc` (`internal/hcrpc/hcrpc.go:52-53`, `internal/herdrcore/herdrcore.go:26-41,124-129`): Expand reads all six `lotan.{fleet,bead,attention,tab_name,tab_seq,close_on_exit}` labels first, falling back to `shachar.{fleet,bead,attention,tab_name,tab_seq,close_on_exit}`; writes the namespace matching the home terminal's fleet label (`lotan.*` if home has `lotan.fleet`, else `shachar.*`) so active `tevel` fleets keep adopting workers across restarts.
  - `tmux` (`internal/tmux/tmux.go:65-66`): Expand reads `@lotan_{title,fresh}` with fallback to `@shachar_{title,fresh}`, writes `@lotan_*`.
  - Worktree sweep (`internal/worktreesweep/save.go:16,20,24,174-175`, `apply.go:28,33,354`, `inventory.go`): Expand writes `refs/lotan/reaped/`, `.lotan-sweep-`, `lotan-worktree-sweep-commented`, `lotan-worktree-sweep.lock`, `lotan-sweep` git author/messages, and reads/expires BOTH `refs/lotan/reaped/` + `refs/shachar/reaped/`, BOTH quarantine prefixes, BOTH ledger files, and BOTH `cfg.Worktree.NameTemplate` + legacy `tevel-sched-{slug}` worktrees.
  - Defaults preserved during Expand (`internal/config/types.go:522,607`): `worktree.name_template = "tevel-sched-{slug}"`, `fleet.slice = "tevel-fleet"` (flipped to `"lotan-{slug}"` and `"lotan-fleet"` in Phase 3 Contract).
  - Ephemeral per-invocation names flipped in Phase 1B: `limits.ScopeUnit` (`internal/limits/limits.go:234`: `"lotan-worker-..."`), desktop notification (`internal/notify/desktop.go:25,36`: `"lotan: "`, `--app-name=lotan`), Seatbelt temp file (`internal/sandbox/seatbelt.go:39`: `"lotan-sandbox-*.sb"`).

---

## Phase 2: Operator Migration & Infra Verification Checkpoints (`needs-human`)

Phase 2 consists of three explicit operator checkpoints (no unverified flag-days):

1. **Checkpoint `2.1` — Bridge Rollout on `tevel` (`shachar/0.7.x`):**
   - Release `shachar/0.7.x` merges and publishes.
   - `tevel` upgrades `0.7.0` -> `shachar/0.7.x` via `shachar update` (or auto-update).
   - Gate: `shachar verify` exits `0` and a live loop tick completes on `tevel`.
2. **Checkpoint `2.2` — Full `tevel` Migration to `lotan` (`v0.8.0`):**
   - Release `v0.8.0` publishes `lotan-*` and `lotan-server-*`.
   - `tevel` crosses the bridge (`shachar update` downloads `v0.8.0`, installs `lotan` + `lotan-server`).
   - Stop `tevel` loops & hub; run `lotan migrate-home` (preview) -> `lotan migrate-home --apply`.
   - Migrate `tevel` repository: `git mv .agents/scheduler.toml .agents/lotan.toml`, reconcile `.lotan/` + `lotan-*` (`lotan update --assets-only`), remove legacy `.shachar/` and `shachar-*` formulas/wrappers, relabel `hc` home terminal `lotan.fleet=<fleet>`, switch systemd service/slice to `lotan-server` & `lotan-fleet`.
   - Migrate Grafana fleet dashboard (`infra/terraform/grafana/dashboards/` in `tevel`, applied by self-hosted runner):
     1. Apply OR-queries (`tevel_* or lotan_*`) across all dashboard panels and alerts.
     2. Set `[telemetry] namespace = "lotan"` in `tevel`'s home-local `~/.lotan/config.toml` and run `lotan init` (re-rendering `otlp.env` with `LOTAN_TELEMETRY_*`).
     3. Verify live `lotan_*` metrics, traces, and logs populate every Grafana panel.
     4. Apply `lotan_*`-only Grafana dashboard (`uid: lotan-fleet`, dropping `tevel_*` OR branches).
   - Gate: `lotan verify` exits `0` and a live `lotan` loop completes cleanly on `tevel`.
3. **Checkpoint `2.3` — `tehom.io` Infrastructure Verification (gates Task `3.1`):**
   - From a `lotan-trusted` runner, verify:
     1. `registry.tehom.io/ci-mise:latest` pulls cleanly over TLS and matches `registry.rinn.io/ci-mise:latest`.
     2. Vault `registry/push` credentials authenticate against `registry.tehom.io/lotan-server`.
     3. `https://vault.prod.tehom.io` is reachable over TLS and accepts GitHub OIDC JWT audience `https://vault.prod.tehom.io` for role `lotan-release`.

---

## Phase 3: Contract & OpenSpec Realm Cutover (`v0.9.0`)

Gated strictly on Phase 2 checkpoints (`2.2` for code contract, `2.3` for CI `tehom.io` cutover):

1. **Live CI `rinn.io` -> `tehom.io` cutover (Task `3.1`):**
   - Update `.github/workflows/{release,nightly_publish,nightly_tests,release_rehydrate}.yml`, `.github/actions/buildkit-client/action.yml`, `.config/mise/scripts/lotan-server-image.sh`, and `cmd/lotan-server/Dockerfile` to `registry.tehom.io/ci-mise:latest`, `registry.tehom.io/lotan-server`, and `https://vault.prod.tehom.io` (including `jwtGithubAudience`), and drop any remaining `shachar/*` tag compatibility in release/nightly scripts.
2. **Hub & Updater contract (Task `3.2`):**
   - Delete `proto/shachar/` and `internal/hubserver/legacy_grpc.go` + client `Unimplemented` fallback.
   - Bump `internal/hubversion/min_version` from `0.0.0` to `0.8.0`.
   - Flip `internal/hubclient/autostart.go:193` machine-ID salt from `"shachar-hub\x00"` to `"lotan-hub\x00"` and remove `shachar-server` `find()` fallback.
   - Remove legacy `shachar_session` cookie acceptance/clearing from `internal/hubserver/auth.go`.
   - Strip `shachar/*` tag prefix, `shachar-*` asset fallback, `.shachar/harness/...` transition check, and `$XDG_STATE_HOME/shachar/reconciled` fallback from `internal/update/`.
3. **Adapters, overlay, install, archive & eval/bench contract (Task `3.3`):**
   - Drop `LegacyGeneratedMarker`, `"_shachar"` manifest key, `LegacyOverlaySourceMarker` / `shachar-overlay-{append,override}`, `IsShacharFormula` (`shachar-`/`mol-shachar-` recognition), `.shachar/` harness/reconcile fallbacks in `internal/install/{reconcile,harness,legacy_lotan,overlay_formulas}.go`, and `"shachar.*/v1"` read fallbacks in `internal/{bench,skilleval,personaeval,contexteval}`.
4. **Config, home/XDG, env, migration command & runtime contract (Task `3.4`):**
   - Delete `internal/homemigration/` and unregister/delete `cmd/lotan/migrate_home_cmd.go` in the same PR that removes `LegacyAppDirName` (`.shachar`) and fallback from `internal/fspath/` and `internal/config/layout.go` (keeping `go test ./...` standalone-green).
   - Remove `LegacyNeutralConfigRelPath` (`.agents/scheduler.toml`) and `.shachar/` repo fallback from `internal/config/`, `internal/assetroots/`, `internal/tiers/{load,tiers,agy}.go`, `internal/lifecycleconfig/`, `internal/pricing/`.
   - Flip defaults in `internal/config/types.go`: `worktree.name_template = "lotan-{slug}"`, `fleet.slice = "lotan-fleet"`, `DefaultRefresh().Paths` (`.lotan`), and `internal/tracker/tracker.go` Dolt commit prefix (`"lotan " + point`).
   - Remove all `TEVEL_*` and `SHACHAR_*` env var fallbacks and dual-exports across `internal/{config,netutil,worker,usage,headless,limits}` and `cmd/lotan*`.
   - Drop `shachar.*` `hc` labels (all 6), `@shachar_*` `tmux` options, and `refs/shachar/reaped/` / `.shachar-sweep-` / `tevel-sched-` sweep fallbacks.
5. **Telemetry, harness extension & legacy binary contract (Task `3.5`):**
   - Remove `[telemetry] namespace` from `internal/config/telemetry.go` and all `tevel.*` constants/branches from `internal/telemetry/`, `internal/sessiontrace/`, `internal/journalotel/`, and `.lotan/harness/lotan/` (emitting `lotan.*`, `lotan.version`, `service.name="lotan"`, `service.namespace="lotan"`, `lotan-telemetry/1`, `<tmp>/lotan-telemetry-<uid>`, `LOTAN_TELEMETRY_*`, and `~/.lotan/usage.json` only).
   - Replace `cmd/shachar/testdata/shachar_mimir_metric_names.json` with `cmd/lotan/testdata/lotan_mimir_metric_names.json`.
   - Delete `cmd/shachar/` and `cmd/shachar-server/`.
6. **OpenSpec realm rename & documentation sync (Task `3.6`):**
   - Rename `openspec/specs/shachar/` -> `openspec/specs/lotan/`, updating `openspec/specs/lotan/README.md` realm IDs and paths (`cmd/lotan/`, `internal/`, `.lotan/`, `.agents/lotan.toml`).
   - Update any still-unarchived changes under `openspec/changes/*/specs/shachar/` (currently `agentic-benchmark-suite`, `multi-provider-model-flipping`, `repo-cicd` — whichever remain unarchived) to `specs/lotan/`.
   - Update `docs/scheduler*.md` and `.agents/docs/` references from `shachar` to `lotan`.
   - Verify zero remaining `tevel`/`shachar`/`rinn.io` references in shipped code, assets, CI, and specs (excluding historical `openspec/changes/archive/` and `CHANGELOG.md`).
7. **Closing Operator Checkpoint `3.7`:**
   - Release `v0.9.0`.
   - On `tevel`: stop loop, remove temporary `namespace = "lotan"` line from `~/.lotan/config.toml`, run `lotan update` -> `v0.9.0`, run `lotan verify`, restart `lotan-server` + `lotan` loop, and verify live loop + Grafana + `registry.tehom.io/lotan-server:0.9.0`.

---

## Failure Modes & Rollback Plan

| Phase & Risk | Failure Mode | Mitigation & Rollback |
|---|---|---|
| **1A: Bridge self-updater** | Bug in `v*` tag parsing or binary replacement stalls `tevel` updates or breaks `reload.Exec`. | Bridge `shachar/0.7.x` runs full behavioral tests against fake `gh` outputs covering `0.7.0 -> 0.7.x -> 0.8.0` and `reload.Exec` atomicity. Rollback: delete/mark-draft `v0.8.0` or pin `tevel` binary back to `shachar/0.7.x` / `0.7.0`. |
| **1A/1B: Hub gRPC cutover** | Misregistered `shachar.hub.v1` alias drops live `tevel` loop connections on hub upgrade. | Integration test verifies BOTH a raw `shachar.hub.v1.HubService` gRPC client and a `lotan.hub.v1.HubService` client against one `hubserver.Server`, plus `lotan` client fallback against a `shachar.hub.v1`-only stub. Rollback: restart `shachar-server` `0.7.0` / `0.7.x`. |
| **2: `lotan migrate-home` lock contention or crash mid-move** | Running loop or hub mutates `~/.shachar/` during move, or power loss interrupts move. | Pre-flight non-blocking `flock` refuses if any `scheduler.lock`, `usage.lock`, or `hub-server.lock` is held. `O_NOFOLLOW` + `RENAME_NOREPLACE` + external journal (`lotan-home-migration.json`) + `0700` backup dirs enable deterministic `lotan migrate-home --rollback`. |
| **2: Grafana dashboard blind spot** | Flipping `namespace = "lotan"` before OR-queries land blanks live alerts/panels. | Checkpoint `2.2` strictly sequences: OR-queries applied first -> flip `namespace = "lotan"` -> verify live `lotan_*` series -> drop `tevel_*` branches. Rollback: delete `namespace = "lotan"` line in `~/.lotan/config.toml` and restart loop (immediate revert to `tevel_*`). |
| **3: `rinn.io` -> `tehom.io` CI switch** | Vault OIDC `jwtGithubAudience` mismatch or missing `registry.tehom.io/ci-mise:latest` breaks nightly/release CI. | Strictly gated on Checkpoint `2.3` live runner verification before Task `3.1` merges. Rollback: single PR revert on `.github/` + `lotan-server-image.sh` + `Dockerfile`. |
| **3: `tevel` left `namespace = "lotan"` in `~/.lotan/config.toml` on `v0.9.0` upgrade** | Strict TOML decoder refuses unknown `telemetry.namespace` key on `v0.9.0` start. | Documented explicitly as step 1 of Checkpoint `3.7` (remove the single home-local line before starting `v0.9.0`). Rollback: re-pin `v0.8.0` binary or delete that line. |

---

## Testing Strategy (`docs/testing.md` Compliance)

Every test added or modified MUST protect an observable behavioral contract through public interfaces or native validators — **zero prose assertions, zero static config inventory checks, zero private-internal assertions**:

1. **Private-root & config dual-lookup:** Behavioral tests for `fspath.ActivePrivateRoot` (`~/.lotan` preferred, `~/.shachar` fallback, symlink refused via `O_NOFOLLOW`), `config.ResolvePolicyPath` (`.agents/lotan.toml` preferred, `.agents/scheduler.toml` fallback, both-present explicit ambiguity error), and `config.Load` `[telemetry] namespace` validation (`"tevel"` default, `"lotan"` accepted, unknown refused).
2. **`lotan migrate-home` transaction & safety:** Behavioral tests covering dry-run no-mutation, `--apply` atomic move of home + XDG dirs + `otlp.env` key upgrade, `--rollback` exact restoration, active `flock` refusal, existing-destination refusal, and `O_NOFOLLOW` symlink refusal.
3. **Self-updater bridge & `hubversion`:** Behavioral tests in `internal/update` and `internal/hubversion` proving `shachar/0.7.x` discovers and downloads `v0.8.0` `lotan-*` + `lotan-server-*` assets, installs sibling `lotan`/`lotan-server`, verifies checksums, and `hubversion.Admits` normalizes leading `v`.
4. **Dual-service Hub gRPC & cookie auth:** End-to-end loopback tests in `internal/hubserver` and `internal/hubclient` verifying `/lotan.hub.v1.HubService/*` and `/shachar.hub.v1.HubService/*` both register and stream, client fallback on `codes.Unimplemented`, and `lotan_session` + legacy `shachar_session` cookie auth/logout.
5. **Dual-namespace telemetry (Go + TS):** Behavioral tests in `internal/telemetry` and `.lotan/harness/lotan` (`mise run harness-telemetry:test`) proving `namespace = "tevel"` emits `tevel.*` / `tevel.shachar.version` / `service.namespace="tevel"`, `namespace = "lotan"` emits `lotan.*` / `lotan.version` / `service.namespace="lotan"`, `PI_SUBAGENT_EXTENSION_BINDINGS` reads both `lotan-telemetry/1` and `tevel-telemetry/1`, and `otlp.env` rejects duplicate mixed-prefix keys.
6. **Runtime dual-read & reconcile:** Behavioral tests for dual env precedence (`LOTAN_*` beats `TEVEL_*`/`SHACHAR_*`), `hc` `lotan.fleet`/`shachar.fleet` adoption, `tmux` `@lotan_*`/`@shachar_*` read fallback, `worktreesweep` dual hidden-ref expiration, and `install.Reconcile` removing obsolete marker-bearing `shachar-*` wrappers/formulas.
7. **Native static validators (every PR):** `mise run go:generate`, `mise run go:test`, `mise run go:lint`, `mise run go:adapters:check`, `mise run go:skills:lint`, `mise run go:personas:lint`, `mise run go:context:lint`, `mise run go:standards:check`, `mise run go:bench:validate`, `mise run repo:lint` (`actionlint`, `shellcheck`, `yamllint`, `taplo`, `buf lint`), `mise run harness-telemetry:test`, `mise run hubui:test`, and `mise run go:repro`.
