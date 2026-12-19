# Design: Harden OS Sandbox Confinement (`harden-os-sandbox-confinement`)

## 1. Grounding & Code Anchors

| Surface | Existing Implementation | Key Gap |
|---|---|---|
| Sandbox contract & masks | `internal/sandbox/sandbox.go:49-75, 170-192` | `Spec` lacks `SchedulerRunDir`, stealth `TrackerDir`/`OpenSpecRoot`, `Harness`, `XDGConfigHome`, `AllowCredentialPaths`, `UpstreamProxy`, `ServerAddress`, `ServerTokenFile`; `Wrapper.Wrap` cannot return env overrides/unsets; `sensitiveHome` has only 7 entries. |
| Linux `bwrap` backend | `internal/sandbox/bwrap.go:19-75` | Refuses `proxy-only`; omits `--unshare-pid`/`--unshare-ipc`/`--unshare-uts`/`--new-session`; does not isolate `~/.shachar`/`~/.lotan`; uses `os.Stat` (misses symlinks); does not protect `.git` paths. |
| macOS Seatbelt backend | `internal/sandbox/seatbelt.go:23-101` | `sensitiveHome` lacks `withResolved` and `file-write*` deny; `withResolved` uses `filepath.EvalSymlinks` (fails on non-existent paths); `proxy-only` opens `localhost:*`; no `~/.shachar`/`~/.lotan` deny-by-default; no `.git` write denies. |
| Sandbox config schema | `internal/config/enterprise.go:51-62, 151-159, 231-247`; `cmd/shachar/config_cmd.go:333-339, 517-523` | Missing local-only `proxy` and `allow_credential_paths` keys and validation. |
| Private home config load | `internal/fspath/private_path.go:97-169`; `internal/config/layout.go:494-522`; `cmd/shachar/cli_paths.go:125-179` | `bwrap --bind` into tmpfs creates `0755` ancestors rejected by `checkDir` (`mode & 0o077 != 0`); Seatbelt returns `EPERM` on `~/.shachar/config.toml` which `openHomeLayer`/`openUserGlobalPath` treats as fatal. |
| Worker CLI subcommands | `cmd/shachar/report_cmd.go:331`; `cmd/shachar/question_cmd.go:155`; `cmd/shachar/admission_molecule_cmd.go:35, 84, 109`; `internal/store/store.go:132-241` | All call `buildConfig`; `molecule` calls `st.LoadBoard()` (which `ReadDir`s `<StateDir>/runs/`) solely to read `schedulerState.IgnoredBeads` (`store.go:232`). |
| Worker wrapper & CLI | `internal/worker/worker.go:407-449, 538-574`; `cmd/shachar/worker_cmd.go:215-267`; `cmd/shachar/main.go:213-226` | `workerSandboxSpec` populates only `RepoDir`, `HomeDir`, `GitCommonDir`; `worker.Run` cannot apply sandbox env deltas; no hidden proxy-bridge entrypoint. |
| Stealth init, verify, conduct | `internal/install/stealth.go:224-287`; `cmd/shachar/init_stealth.go:78-117`; `cmd/shachar/verify_cmd.go:77-146, 207-263`; `cmd/shachar/conduct.go:76-94` | `writeStealthConfig` omits `[worker.sandbox]`; `verify` never checks sandbox posture; `runConduct` never warns on unsandboxed stealth runs. |

---

## 2. Architectural Route Trade-Offs

### 2.1 Private Home (`~/.shachar` / `~/.lotan`) Isolation vs Worker CLI Subcommands

| Route | Shape | Failure Mode / Cost | Verdict |
|---|---|---|---|
| **A (Recommended): Deny-by-default on `~/.shachar` + `~/.lotan`, narrow allowlist (`StateRunDir` + `SchedulerRunDir` RW, stealth RO/RW, `usage.json` RO), `--perms 0700 --dir` ancestors on `bwrap`, `LoadOptions{TolerateUnreadableHome}` for worker CLI subcommands, and `st.LoadRun(SchedulerRunID)` in `molecule`** | `bwrap` mounts `0700` tmpfs + `0700` ancestor dirs; Seatbelt denies subpath and re-allows narrow subpaths. Worker CLI subcommands keep full committed-policy checks while tolerating `EPERM`/`ENOENT` on home config layers when env supplies repo+state. | `shachar ask` inside a sandbox skips operator webhook dispatch because `~/.shachar/config.toml` is hidden (desirable: webhook URLs are secrets). | **Selected** — strongest isolation, works identically on Linux & macOS, zero new daemon or IPC protocol. |
| **B: Re-expose `~/.shachar/config.toml` RO into the sandbox** | Avoids updating worker CLI subcommands. | Leaks operator `[notifications] webhook_url`, `[worker.env]` secrets, and local configuration to every untrusted agent. | **Rejected** — violates D1 secret isolation. |
| **C: Proxy all worker CLI subcommands over a host RPC socket** | Eliminates `StateRunDir`/`SchedulerRunDir` binds entirely. | Major cross-cutting protocol addition (`report`/`pr`/`done`/`blocked`/`exhausted`/`ask`/`molecule`) outside this milestone's scope. | **Rejected** — revisit only if future threat model requires hiding even the run's own journal. |

### 2.2 Cross-Platform `network = "proxy-only"` Relay

| Route | Shape | Failure Mode / Cost | Verdict |
|---|---|---|---|
| **A (Recommended): Zero-dependency in-process Go raw TCP↔(UDS↔)TCP stream relay in `shachar worker` + hidden `shachar _sandbox-proxy-bridge` on Linux** | Host relay dials configured upstream proxy (raw TCP for `http://`, TLS with `ServerName` + custom CA via `internal/netutil` for `https://`). Linux uses `bwrap --unshare-net` + `0700` UDS bind-mount + self-exec bridge listening on `127.0.0.1:<ephemeral>`. macOS binds relay on `127.0.0.1:<ephemeral>` and restricts Seatbelt to `(remote ip "localhost:<ephemeral>")`. | Requires upstream proxy (fails closed without one); `shachar` binary must be readable inside `bwrap` (already true under `--ro-bind / /`, plus explicit `--ro-bind` if `exe` sits under `~/.shachar`/`~/.lotan`). | **Selected** — zero external binaries (`socat`/`slirp4netns`), preserves end-to-end TLS `CONNECT` and proxy auth headers, closes macOS `localhost:*` bypass. |
| **B: External `socat` or `slirp4netns` subprocess** | Delegates netns bridging to external tools. | Adds non-standard host runtime dependencies that break minimal corporate Linux images and complicate lifecycle cleanup. | **Rejected** — violates zero-external-dependency requirement (D3). |
| **C: HTTP-parsing / TLS-MITM proxy in `shachar`** | Re-parses HTTP requests and re-terminates TLS. | Breaks certificate pinning, requires ephemeral CA trust injection, high complexity, duplicates corporate proxy egress policy. | **Rejected** — raw stream forwarding delegates egress policy cleanly to the upstream proxy. |

### 2.3 In-Sandbox `.git` Escape Hardening (D4)

| Route | Shape | Failure Mode / Cost | Verdict |
|---|---|---|---|
| **A (Recommended): Keep `<GitCommonDir>` writable and overlay read-only protections on `hooks`, `config`, `info`, `modules`, `worktrees/<name>/config.worktree`, and linked-worktree `<WorktreeDir>/.git` (strictly non-mutating on host)** | Seatbelt denies `file-write*` unconditionally by path (works even when paths do not yet exist, plus `.lock` siblings). `bwrap` emits `--ro-bind <p> <p>` after all `--bind` mounts for every existing target (causing `EROFS` on write and `EBUSY` on unlink/rename). | On Linux `bwrap`, a path that does not exist on disk yet (notably `config.worktree` in repos with `extensions.worktreeConfig = true` or a deleted `hooks/` dir) cannot be bind-mounted without mutating the host `<GitCommonDir>`. Documented explicitly as a known Linux `bwrap` residual. | **Selected** — preserves `git commit`/`fetch`/`push`/`branch`/`pack-refs` without racing concurrent workers on host `.git` mutations. |
| **B: Mount `<GitCommonDir>` RO and selectively RW-bind `objects/`, `refs/`, `logs/`, `worktrees/<name>/`** | Blocks creating new top-level entries in `<GitCommonDir>`. | Breaks `git` operations that atomically create root-level lockfiles (`packed-refs.lock`, `FETCH_HEAD`, `ORIG_HEAD`, `HEAD.lock` in main checkouts). | **Rejected** — breaks normal Git workflows. |
| **C: Pre-create missing `hooks`/`modules`/`config.worktree` stubs in host `<GitCommonDir>` during `Wrap`** | Allows `bwrap` to `--ro-bind` previously absent paths. | Mutates user `.git/` directories, races across parallel workers sharing `<GitCommonDir>`, and leaves orphaned files on `SIGKILL`. | **Rejected** — unsafe host mutation. |

---

## 3. Detailed Architecture

### 3.1 Configuration Schema & Validation (`internal/config`, `cmd/shachar/config_cmd.go`)

1. **`config.Sandbox` (`internal/config/enterprise.go:51-62`):**
   ```go
   type Sandbox struct {
       Backend              string     `toml:"backend"`
       Network              string     `toml:"network"`
       Proxy                string     `toml:"proxy"`
       ExtraROPaths         StringList `toml:"extra_ro_paths"`
       ExtraRWPaths         StringList `toml:"extra_rw_paths"`
       AllowCredentialPaths StringList `toml:"allow_credential_paths"`
       Command              StringList `toml:"command"`
   }
   ```
   - `DefaultSandbox()` keeps `Backend: "none"`, `Network: "full"`, `Proxy: ""`, `ExtraROPaths: []string{}`, `ExtraRWPaths: []string{}`, `AllowCredentialPaths: []string{}`, `Command: []string{}`.
   - **Local-only trust boundary:** Both new keys live under `[worker.sandbox]`, which is already listed in `localOnlyTables` (`internal/config/enterprise.go:153`), so `refuseCommittedLocalOnly` rejects them in `.agents/scheduler.toml` before decode naming `worker.sandbox.proxy` / `worker.sandbox.allow_credential_paths`.
   - **`validateSandbox` (`internal/config/enterprise.go:231-247`):**
     - `Proxy` (when non-empty): refuse control chars (`hasControl`), require valid `url.Parse` with scheme `"http"` or `"https"`, non-empty `Hostname()`, no path/query/fragment beyond optional `"/"`, and if an explicit port is given, digits-only `1..65535`. Refusal messages MUST name `worker.sandbox.proxy` and the rule, **never echoing the raw URL** (it may contain `user:pass@`).
     - `AllowCredentialPaths`: every entry must be non-empty, control-char-free, and either absolute (`filepath.IsAbs(p)`) or start with `"~/"`. Explicitly refuse bare `"~"` (home root) and any relative path. (Path-overlap checks against `server.token` run in `internal/sandbox` once `HomeDir` and `Server.TokenFile` are known, and are also invoked by `shachar verify`.)
   - **`cmd/shachar/config_cmd.go:333-339, 517-523`:** Add `Proxy string` (`json:"proxy"`) and `AllowCredentialPaths []string` (`json:"allow_credential_paths"`, `nonNilStrings(...)`) to `configSandboxDocument`. For `Proxy`, redact any URL userinfo (`user:pass@` → `redacted@`) before JSON emission so `shachar config` never prints proxy credentials.

2. **Tolerating Unreadable Home Config in Worker CLI Subcommands:**
   - Add `type LoadOptions struct { TolerateUnreadableHome bool }` and `LoadWithOptions(repoRoot, explicit string, opts LoadOptions) (Config, error)` in `internal/config/load.go` (`Load` delegates with zero options).
   - In `openHomeLayer` and `openUserGlobalPath` (`internal/config/layout.go:494-522`), wrap the underlying `fspath` error with `%w` (or check `errors.Is(err, fs.ErrPermission)` directly): when `TolerateUnreadableHome` is true and `errors.Is(err, fs.ErrPermission)` (`EPERM`/`EACCES`), return `(nil, nil)` as if absent. Symlinks (`fspath.ErrUnsafePrivatePath`), foreign owners, bad modes, malformed TOML, and committed-layer trust violations remain fatal.
   - In `config.LoadWithOptions` (`internal/config/load.go`), skip `validateTierRefs` when `opts.TolerateUnreadableHome` is true: `validateTierRefs` reads `~/.shachar/tiers.toml`, `~/.shachar/repos/<key>/tiers.toml`, and `os.OpenRoot("~/.shachar")` (`overlay/`), which are hidden inside the sandbox (`EPERM` on Seatbelt, `ENOENT` on `bwrap`), while worker CLI subcommands never consume tier bindings (committed-layer trust checks in `processConfigLayer` and `validate` still run unconditionally).
   - Add `buildWorkerClientConfig(opts options) (config.Config, error)` in `cmd/shachar/cli_paths.go`:
     - When `opts.config == ""` and `os.Getenv(config.ConfigPathEnv) == ""`, and both repo (`opts.repo` or `$TEVEL_SCHEDULER_REPO`) and state dir (`opts.stateDir` or `$TEVEL_SCHEDULER_STATE_DIR`) are supplied:
       - Call `config.LoadWithOptions(repoRoot, "", config.LoadOptions{TolerateUnreadableHome: true})`, apply `stateDir`, and call `fspath.EnsurePrivateDir(cfg.StateDir)` only when `cfg.StateDir == layout.DefaultStateDir`, tolerating `fs.ErrPermission` (the host wrapper already ensured `StateRunDir` and `SchedulerRunDir` `0700` before entering the sandbox).
     - Otherwise delegate unchanged to `buildConfig(opts)` (preserving explicit `--config`, `TEVEL_SCHEDULER_CONFIG`, and `[notifications]` outside a sandbox).
   - Wire `buildWorkerClientConfig` into worker-invoked subcommands: `report`, `pr`, `done`, `blocked`, `exhausted` (`cmd/shachar/report_cmd.go:331`), `ask` (`cmd/shachar/question_cmd.go:155`), and `molecule` (`cmd/shachar/admission_molecule_cmd.go:35`).
   - Update `cmd/shachar/admission_molecule_cmd.go:84, 109`: replace `st.LoadBoard()` with `sched, err := st.LoadRun(config.SchedulerRunID)` and read `sched.IgnoredBeads`. Because `Board.IgnoredBeads` is exclusively `schedulerState.IgnoredBeads` (`internal/store/store.go:232`), `shachar molecule` no longer calls `os.ReadDir(<StateDir>/runs/)` and works identically under both `bwrap` and Seatbelt without exposing sibling run directories.

---

### 3.2 Sandbox Contract, Sensitive Paths, & `allow_credential_paths` (`internal/sandbox/sandbox.go`)

1. **Updated `Spec`, `Host`, and `Wrapper`:**
   ```go
   type Spec struct {
       WorktreeDir          string
       GitCommonDir         string
       StateRunDir          string
       SchedulerRunDir      string // <StateDir>/runs/_scheduler (RW for shachar molecule)
       RepoDir              string
       AssetsRoot           string // stealth only: ~/.shachar/user-assets (RO)
       RenderedRoot         string // stealth only: ~/.shachar/repos/<key>/rendered (RO)
       TrackerDir           string // stealth only when externalized: ~/.shachar/repos/<key>/tracker (RW)
       OpenSpecRoot         string // stealth only: ~/.shachar/repos/<key>/openspec (RW)
       HomeDir              string
       XDGConfigHome        string // ambient XDG_CONFIG_HOME (for masking $XDG_CONFIG_HOME/{shachar,lotan}/otlp.env)
       Harness              string // active harness: "pi" | "claude" | "codex" | "generic" | ""
       ExtraRO              []string
       ExtraRW              []string
       AllowCredentialPaths []string // local-only RO opt-in applied after masks
       Network              string
       Proxy                string // [worker.sandbox] proxy (optional; env fallback in Host.LookupEnv)
       ServerAddress        string // [server] address (default config.DefaultServerAddress)
       ServerTokenFile      string // [server] token_file (default config.DefaultServerTokenFile)
   }

   type WrapResult struct {
       Argv         []string
       EnvOverrides map[string]string
       EnvUnset     []string
       Cleanup      func() // never nil when err == nil; idempotent
   }

   type Wrapper interface {
       Name() string
       Wrap(argv []string, spec Spec) (WrapResult, error)
   }

   type Host struct {
       GOOS       string
       LookPath   func(file string) (string, error)
       TempDir    string
       Executable func() (string, error)   // default os.Executable (for Linux proxy bridge self-exec)
       LookupEnv  func(key string) (string, bool) // default os.LookupEnv (for host proxy env fallback)
   }
   ```
   - `ValidateHost(cfg config.Sandbox, serverAddr, serverTokenFile, homeDir string, host Host) error`: exported verification entrypoint shared by `shachar verify` (checks `Select`, `ResolveUpstreamProxy` when `network == "proxy-only"`, and `validateCredentialOptIns` when `allow_credential_paths` is non-empty).

2. **Private App Roots (D1):**
   - `privateAppDirNames = []string{".shachar", ".lotan"}` — both `<HomeDir>/.shachar` and `<HomeDir>/.lotan` are denied by default (read and write) on both backends, future-proofing against the Lotan rebrand.
   - Narrow re-exposed allowlist under private app roots:
     - **RO:** `AssetsRoot`, `RenderedRoot`, `<HomeDir>/.shachar/usage.json`, `<HomeDir>/.lotan/usage.json`, and `exe` (the resolved `shachar` binary path, ONLY if `exe` itself resides under `~/.shachar` or `~/.lotan`).
     - **RW:** `StateRunDir`, `SchedulerRunDir`, and (ONLY when distinct from `RepoDir` and under a private app root) `TrackerDir` and `OpenSpecRoot`.
   - **Pre-launch host setup (`worker.go`, keeping `workerSandboxSpec` pure):** Keep `workerSandboxSpec` (`cmd/shachar/worker_cmd.go`) strictly side-effect-free (populating `AssetsRoot`, `RenderedRoot`, externalized `TrackerDir`, and `OpenSpecRoot` from `assetroots.Load(cfg)` when stealth without creating directories). Perform pre-`Wrap` `0700` directory creation inside `worker.Run`'s `wrapSandbox` right before `w.Wrap` (when a non-`none` sandbox is active): ensure `SchedulerRunDir` (`filepath.Join(cfg.StateDir, "runs", config.SchedulerRunID)`) and stealth `OpenSpecRoot` exist as `0700` on the host so `bwrap --bind` always has an existing mount source (use `fspath.EnsurePrivateDir` for paths under `~/.shachar`/`~/.lotan`, and `os.MkdirAll(..., 0o700)` for external custom `--state-dir` paths so `ErrOutsidePrivateRoot` is never triggered; empty `runs/_scheduler` is safely ignored by `journal.DiscoverRunIDs`, `internal/journal/journal.go:529-534`).

3. **Expanded `sensitiveHome` & Cross-Harness Auth Masking (D1 & D2):**
   - Always masked relative to `HomeDir`:
     - Cloud & infra credentials: `.ssh`, `.aws`, `.gnupg`, `.kube`, `.vault-token`, `.netrc`, `.config/gcloud`, `.azure`
     - Forge / VCS / package / container credentials: `.config/gh`, `.config/hub`, `.git-credentials`, `.docker/config.json`, `.npmrc`, `.pypirc`, `.cargo/credentials.toml`, `.cargo/credentials`, `.gem/credentials`
     - Telemetry credentials: `.config/shachar/otlp.env`, `.config/lotan/otlp.env`
     - Shell & REPL histories: `.bash_history`, `.zsh_history`, `.local/share/fish/fish_history`, `.history`, `.sh_history`, `.python_history`, `.node_repl_history`, `.psql_history`
     - Third-party agent auth dirs: `.gemini`, `.config/opencode`, `.config/anthropic`, `.config/openai`, `.cursor`, `.codeium`, `.config/github-copilot`
   - Dynamic `$XDG_CONFIG_HOME` OTLP masks: when `Spec.XDGConfigHome` is absolute, also mask `<XDGConfigHome>/shachar/otlp.env` and `<XDGConfigHome>/lotan/otlp.env` (deduplicated against `~/.config/...`).
   - Harness-aware cross-agent auth masking (prevents a `pi` worker from stealing `.claude`/`.codex` tokens, etc., without breaking the active harness's own auth):
     - Harness auth map: `"pi"` → `[".pi/agent/auth.json"]`; `"claude"` → `[".claude", ".claude.json"]`; `"codex"` → `[".codex"]`.
     - Mask every harness's entries EXCEPT the active `Spec.Harness` (`"generic"` or `""` masks all three).

4. **`allow_credential_paths` Security Invariants (D2):**
   - `validateCredentialOptIns(raw []string, homeDir, serverTokenFile string) ([]string, error)`:
     - Expands `~/` against `homeDir`; refuses empty, relative, control-char, or bare `~` (`homeDir` itself).
     - Computes forbidden token paths: `<homeDir>/.shachar/server.token`, `<homeDir>/.lotan/server.token`, and expanded `serverTokenFile` (if non-empty), plus all symlink-resolved variants via `resolveAllVariants`.
     - For each candidate path `c` (both lexical and symlink-resolved variants via `fspath.ResolvePrefix` / `filepath.EvalSymlinks`):
       - Refuse with `errs.Configf` if `c == homeDir` (or resolved `homeDir`).
       - Refuse with `errs.Configf` if `pathsOverlap(c, tokenPath)` for any forbidden token path — this rejects `~/.shachar/server.token`, `~/.lotan/server.token`, `~/.shachar`, `~/.lotan`, `~`, custom `[server] token_file`, and any symlink pointing at any of them!
     - Applied **read-only only** after all `sensitiveHome` and private-root denies. Never writable even if also listed in `extra_rw_paths`.

---

### 3.3 In-Sandbox `.git` Escape Hardening (`internal/sandbox/gitprotect.go`)

`resolveGitProtectedPaths(worktreeDir, gitCommonDir string) (gitProtection, error)`:
- When `gitCommonDir == ""`: returns empty protection (non-Git directory).
- Returns:
  - `Dirs`: `<GitCommonDir>/hooks`, `<GitCommonDir>/info`, `<GitCommonDir>/modules`
  - `Files`: `<GitCommonDir>/config`, plus all existing `<GitCommonDir>/worktrees/*/config.worktree`
  - `WorktreeConfigFiles`: `<GitWorktreeDir>/config.worktree` (derived by parsing `gitdir: <path>` from `<WorktreeDir>/.git` when `<WorktreeDir>/.git` is a regular file; relative `gitdir:` resolved against `worktreeDir`)
  - `GitFile`: `<WorktreeDir>/.git` **ONLY when `os.Lstat(<WorktreeDir>/.git)` is a regular file** (linked worktree).
    - **Main checkout guard:** When `<WorktreeDir>/.git` is a directory (main checkout), `GitFile` stays empty so `.git` itself remains writable for `objects`/`refs`/`index` while `hooks`/`config`/`info`/`modules` are protected.
    - **Symlink guard:** When `os.Lstat(<WorktreeDir>/.git)` is a symlink, fail closed with `errs.Configf` rather than letting a symlink redirect gitdir protection.
- **Seatbelt (macOS):** Denies `file-write*` unconditionally on all resolved variants (via `fspath.ResolvePrefix`) of `Dirs` (`subpath`), `Files` (`literal` + `.lock` sibling), `WorktreeConfigFiles` (`literal` + `.lock` sibling), `GitFile` (`literal`), and a `(regex #"^<escaped-git-common>/worktrees/[^/]+/config\.worktree(\.lock)?$")` rule — protecting both existing and not-yet-created files/directories with zero host mutation.
- **`bwrap` (Linux):** Strictly non-mutating on host `<GitCommonDir>`. Emits `--ro-bind <p> <p>` AFTER all `--bind` mounts (including `ExtraRW`) for every target among `Dirs`, `Files`, `WorktreeConfigFiles`, and `GitFile` that exists on disk (`os.Lstat`). If a protected entry is a symlink to an existing target, binds the canonical target RO as well. Because a Linux bind-mount point returns `EROFS` on open-for-write and `EBUSY` on `unlink`/`rename`, `git config` lock-and-rename and gitfile replacement both fail. Documented residual: on Linux `bwrap`, a protected path absent on disk (e.g. `config.worktree` before creation, or a manually deleted `hooks/`) cannot be bind-mounted without mutating host `.git/`.

---

### 3.4 Linux `bwrap` Mount & Flag Ordering (`internal/sandbox/bwrap.go`)

`bwrap` applies mounts strictly in argv order (later mount shadows earlier mount):

```text
1. Base isolation flags (D5):
   bwrap --die-with-parent --unshare-pid --unshare-ipc --unshare-uts --new-session
   [--unshare-net]                          # NetworkNone OR NetworkProxyOnly
   --ro-bind / / --dev /dev --proc /proc --tmpfs /tmp

2. ExtraRO binds (existing paths NOT inside ~/.shachar or ~/.lotan):
   --ro-bind <p> <p>

3. Base RW & ExtraRW binds (existing paths):
   WorktreeDir, GitCommonDir, ExtraRW (excluding ~/.shachar / ~/.lotan),
   plus StateRunDir / SchedulerRunDir / TrackerDir / OpenSpecRoot IF outside ~/.shachar & ~/.lotan:
   --bind <p> <p>

4. Private root deny-by-default (D1):
   For each appRoot in [<HomeDir>/.shachar, <HomeDir>/.lotan] where exists(appRoot):
     --perms 0700 --tmpfs <appRoot>

5. Narrow allowlist inside ~/.shachar / ~/.lotan (sorted shallowest-first):
   Collect all existing allowlisted paths P inside appRoot:
     RO: AssetsRoot, RenderedRoot, <appRoot>/usage.json, resolvedExe (if inside appRoot)
     RW: StateRunDir, SchedulerRunDir, stealth TrackerDir, stealth OpenSpecRoot
   Pre-create every unique intermediate directory D strictly between appRoot and P (top-down):
     --perms 0700 --dir <D>                 # satisfies fspath.checkDir (mode & 0o077 == 0)!
   Then mount each P:
     --ro-bind <P> <P>   (or --bind <P> <P> for RW entries)

6. Expanded sensitiveHome & $XDG_CONFIG_HOME/{shachar,lotan}/otlp.env masks (D1/D2):
   Inspect via os.Lstat(p):
     - ENOENT: skip (root is already RO)
     - Symlink: EvalSymlinks -> if target exists, mask target (dir -> --tmpfs, file -> --ro-bind /dev/null);
                if dangling, skip (no host file exists to leak)
     - Directory: --tmpfs <p>
     - Regular/other file: --ro-bind /dev/null <p>

7. Local-only allow_credential_paths — READ-ONLY ONLY (D2):
   For each validated path P that exists on host:
     - If P is inside an appRoot tmpfs, emit --perms 0700 --dir <D> for any uncreated intermediate ancestor D
     - Emit --ro-bind <P> <P>               # NEVER --bind; server.token already refused in step 3.2

8. Git escape hardening — AFTER all --bind mounts (D4):
   For each existing protected git target (hooks, config, info, modules, config.worktree, linked <wt>/.git):
     --ro-bind <p> <p>

9. Linux proxy-only UDS directory bind (D3, NetworkProxyOnly only):
   --bind <udsDir> <udsDir>                 # host 0700 temp dir (e.g. /tmp/shachar-px-XXXXXX) containing r.sock (0600)

10. Separator & command:
    - NetworkFull / NetworkNone:
        -- <agent-argv...>
    - NetworkProxyOnly:
        -- <shachar-exe> _sandbox-proxy-bridge --uds <udsPath> -- <agent-argv...>
```

**Why `--perms 0700 --dir` is mandatory:** `bwrap --bind /a/b/c /a/b/c` into a `--tmpfs /a` implicitly creates `/a/b` with mode `0755`. `fspath.checkDir` (`internal/fspath/private_path.go:109`) rejects any component below `~/.shachar` whose mode has `0o077` bits set (`ErrUnsafePrivatePath`). Emitting `--perms 0700 --tmpfs ~/.shachar` and top-down `--perms 0700 --dir` for every intermediate ancestor guarantees `fspath.OpenPrivateRegular`, `fspath.OpenPrivateDir`, and `fspath.EnsurePrivateDir` pass inside the sandbox.

---

### 3.5 macOS Seatbelt SBPL Precedence Ordering (`internal/sandbox/seatbelt.go`)

Seatbelt evaluates rules **last-match-wins**. Every path passes through upgraded `withResolved(paths)` which returns deduplicated `[clean(p), ResolvePrefix(p), EvalSymlinks(p)]` (and for dangling symlinks, the lexical target resolved against `ResolvePrefix(dir)` so future creation at the target is also covered):

```scheme
(version 1)
(allow default)

;; [1] Blanket write deny
(deny file-write*)

;; [2] Base writable paths (WorktreeDir, GitCommonDir, StateRunDir, SchedulerRunDir,
;;     stealth TrackerDir, stealth OpenSpecRoot, tempDir, /tmp, /private/tmp, ExtraRW,
;;     plus /dev/null, /dev/tty, /dev/dtracehelper, /dev/(tty|pty)*)
(allow file-write*
  (subpath "<resolved-writable>") ...
  (literal "/dev/null") (literal "/dev/tty") (literal "/dev/dtracehelper")
  (regex #"^/dev/(tty|pty)[a-z0-9]*$"))

;; [3] Deny-by-default on ~/.shachar and ~/.lotan (READ + WRITE — overrides [2] and default)
(deny file-read* file-write*
  (subpath "<resolved-home>/.shachar")
  (subpath "<resolved-home>/.lotan"))

;; [4a] Metadata-only traversal on unique intermediate ancestors inside ~/.shachar / ~/.lotan
;;      (required by fspath.ResolvePrefix / EvalSymlinks / Node fs.realpathSync / bd;
;;       grants lstat ONLY — NEVER file-read-data / directory listing)
(allow file-read-metadata
  (literal "<resolved-ancestor>") ...)    ;; every unique ancestor strictly between appRoot and any
                                          ;; allowlisted leaf (StateRunDir, SchedulerRunDir, AssetsRoot,
                                          ;; RenderedRoot, TrackerDir, OpenSpecRoot, usage.json, exe,
                                          ;; or allow_credential_paths inside appRoot), including appRoot

;; [4b] Narrow RO allowlist inside ~/.shachar / ~/.lotan
(allow file-read*
  (subpath "<resolved-assets-root>")      ;; when stealth
  (subpath "<resolved-rendered-root>")    ;; when stealth
  (literal "<resolved-home>/.shachar/usage.json")
  (literal "<resolved-home>/.lotan/usage.json")
  (literal "<resolved-exe>"))             ;; ONLY when shachar exe sits under ~/.shachar or ~/.lotan

;; [4c] Narrow RW allowlist inside ~/.shachar / ~/.lotan
(allow file-read* file-write*
  (subpath "<resolved-state-run>")
  (subpath "<resolved-scheduler-run>")
  ;; stealth TrackerDir and OpenSpecRoot when under private app root
)

;; [5] Expanded sensitiveHome + $XDG_CONFIG_HOME/{shachar,lotan}/otlp.env (READ + WRITE, symlink-resolved)
(deny file-read* file-write*
  (subpath "<resolved-sensitive>") ...)

;; [6] Local-only allow_credential_paths — STRICTLY READ-ONLY (never file-write*)
(allow file-read*
  (subpath "<resolved-cred-path>") ...)

;; [7] Git escape hardening — AFTER all file-write* allows
(deny file-write*
  (subpath "<resolved-git-common>/hooks")
  (literal "<resolved-git-common>/config")
  (literal "<resolved-git-common>/config.lock")
  (subpath "<resolved-git-common>/info")
  (subpath "<resolved-git-common>/modules")
  (literal "<resolved-worktree>/.git")                       ;; linked worktree gitfile ONLY
  (literal "<resolved-git-worktree-dir>/config.worktree")
  (literal "<resolved-git-worktree-dir>/config.worktree.lock")
  (regex #"^<regex-escaped-git-common>/worktrees/[^/]+/config\.worktree(\.lock)?$"))

;; [8] Non-overridable final filesystem guard: NEVER unmask server.token
(deny file-read* file-write*
  (literal "<resolved-home>/.shachar/server.token")
  (literal "<resolved-home>/.lotan/server.token")
  ;; plus resolved Spec.ServerTokenFile if distinct
)

;; [9] Network rules
;;   NetworkNone:      (deny network*)
;;   NetworkProxyOnly: (deny network*)
;;                     (allow network-outbound (remote ip "localhost:<ephemeral-relay-port>"))
;;   NetworkFull:      (covered by allow default)
```

**Invariant verification:**
- `extra_rw_paths = ["~"]` (Step 2) cannot unmask `~/.shachar` (Step 3) or `sensitiveHome` (Step 5), and cannot make `allow_credential_paths` writable (Step 5 denies write; Step 6 allows only `file-read*`).
- `extra_rw_paths = ["<GitCommonDir>"]` (Step 2) cannot make `.git/hooks`, `.git/config`, or `<wt>/.git` writable (Step 7 follows Step 2 and Step 4b).
- Nothing can unmask `server.token` (rejected by validation AND blocked last by Step 8).

---

### 3.6 In-Process Go Proxy Relay & Linux UDS Bridge (`internal/sandbox/proxy.go`, `cmd/shachar/sandbox_proxy_bridge_cmd.go`)

1. **Upstream Resolution (`ResolveUpstreamProxy(cfgProxy, serverAddr string, lookupEnv func(string) (string, bool)) (UpstreamProxy, error)`):**
   - Precedence: `cfgProxy` (`[worker.sandbox] proxy`) → `HTTPS_PROXY` → `https_proxy` → `HTTP_PROXY` → `http_proxy`.
   - Missing upstream → fail closed (`errs.Configf` naming `network "proxy-only"` and the three sources).
   - Parse with `url.Parse`: accept `http` and `https` schemes; resolve default port (`80` for `http`, `443` for `https`); preserve `User *url.Userinfo` in memory (never logged or returned in error strings).
   - **Local `shachar-server` refusal:** Normalize `serverAddr` (default `config.DefaultServerAddress` = `127.0.0.1:7420`). Extract host + port from both upstream and `serverAddr`. If ports match AND either (a) both hosts are loopback/wildcard (`localhost`, `127.0.0.0/8`, `::1`, `0.0.0.0`, `::`) or (b) normalized hostnames match case-insensitively → fail closed with `errs.Configf`.

2. **Host Relay (`ProxyRelay` in `internal/sandbox/proxy.go`):**
   - Raw bidirectional stream forwarder (no HTTP parsing, no TLS termination):
     - On `http://` upstream: `net.Dialer{Timeout: 15 * time.Second}.DialContext(ctx, "tcp", upstream.HostPort)`.
     - On `https://` upstream: `tls.DialWithDialer(&net.Dialer{Timeout: 15 * time.Second}, "tcp", upstream.HostPort, tlsCfg)` where `tlsCfg` carries `ServerName: upstream.Host` and custom CA pool via `internal/netutil` (so TLS-wrapped corporate proxies work transparently without exposing TLS-to-proxy mismatch to `127.0.0.1`).
     - Copies both directions concurrently via `io.Copy`, propagating `CloseWrite()` half-close so HTTP/1.1 `CONNECT` tunnels and chunked streams terminate cleanly; `Close()` cancels context, closes listener, closes active connections, and waits for goroutines.
   - **macOS (`StartTCPProxyRelay`):** Binds `net.Listen("tcp", "127.0.0.1:0")` → ephemeral port `P`. Returns `WrapResult.EnvOverrides` setting all 6 vars (`HTTP_PROXY`, `HTTPS_PROXY`, `http_proxy`, `https_proxy`, `ALL_PROXY`, `all_proxy`) to `http://[userinfo@]127.0.0.1:<P>` and `WrapResult.EnvUnset = []string{"NO_PROXY", "no_proxy"}`. Cleanup closes relay + removes `.sb` file.
   - **Linux (`StartUDSProxyRelay`):**
     - Creates short `0700` temp dir via `os.MkdirTemp(baseTmp, "shachar-px-")` with socket `r.sock` (`0600`). If `len(filepath.Join(baseTmp, "shachar-px-0000000000", "r.sock")) >= 96`, falls back to `"/tmp"` so `sockaddr_un` never hits Linux's 108-byte limit.
     - Passes `--uds <sockPath>` to hidden `_sandbox-proxy-bridge`; if upstream has userinfo, passes it via a single ephemeral env var `SHACHAR_SANDBOX_PROXY_USERINFO` (never on argv/ps!) which the bridge reads, formats into `http://<userinfo>@127.0.0.1:<P>`, and deletes before spawning the agent.
     - Cleanup closes UDS relay and `os.RemoveAll(udsDir)`.

3. **Hidden Self-Exec Helper (`cmd/shachar/sandbox_proxy_bridge_cmd.go` & `cmd/shachar/main.go:214`):**
   - Dispatched directly in `cmd/shachar/main.go` before `commandHandlers` and before `telemetry.Install`:
     ```go
     if command == sandboxProxyBridgeSubcommand {
         return runSandboxProxyBridgeSubcommand(commandArgv, stdout, stderr)
     }
     ```
     This keeps `_sandbox-proxy-bridge` completely hidden from `usage()` and `admissionRootUsage` (zero conflict with `TestAdmissionRootUsageListsEverySubcommand` in `cmd/shachar/program_name_test.go:46`) and installs zero telemetry.
   - Parses `--uds <path>` (`SetInterspersed(false)`), takes trailing `<agent-argv...>` after `--`.
   - Inside `bwrap --unshare-net` (where `bwrap` brings up `lo`), listens on `127.0.0.1:0` → ephemeral port `P`, forwards each accepted TCP connection to `net.Dial("unix", udsPath)` bidirectionally with half-close, rewrites the 6 proxy env vars to `http://[userinfo@]127.0.0.1:<P>`, removes `NO_PROXY`/`no_proxy`/`SHACHAR_SANDBOX_PROXY_USERINFO`, spawns `<agent-argv...>` inheriting stdio, forwards `SIGINT`/`SIGTERM`/`SIGHUP`, waits for exit, closes listener/connections, and exits with the child's exit code (`128+sig` on signal death).
   - **Worker integration (`internal/worker/worker.go:408-446`):** Apply `res.EnvOverrides` and `res.EnvUnset` onto `env` immediately after `wrapSandbox` succeeds and before `cmd.Env = env`.

---

### 3.7 Enterprise / Stealth Posture (`init --stealth`, `verify`, Startup Warning — D6)

1. **`shachar init --stealth` (`internal/install/stealth.go`, `cmd/shachar/init_stealth.go`):**
   - Add `SandboxHost sandbox.Host` to `install.StealthOptions` (zero value → `sandbox.DefaultHost()`).
   - Fix `writeStealthConfig` (`internal/install/stealth.go:254-260`) to split dotted table names at BOTH `md.IsDefined(append(strings.Split(k.table, "."), k.key)...)` (line 254) and `md.IsDefined(strings.Split(k.table, ".")...)` (line 260), and escape the table header regex with `regexp.QuoteMeta(k.table)` (line 259).
   - Probe `sandbox.Select(config.Sandbox{Backend: "auto"}, o.SandboxHost)`:
     - When available: append `{"worker.sandbox", "backend", "\"auto\""}` to the keys written into `repos/<key>/config.toml` (only if `[worker.sandbox] backend` is unset); record `SandboxBackend: "auto"` in `StealthReport` and `initStealthDocument`.
     - When unavailable: do NOT write a broken `backend = "auto"`; set `SandboxWarning` in `StealthReport` and `initStealthDocument` (`json:"sandbox_warning,omitempty"`), printed as a `warning:` line in text output.

2. **`shachar verify` (`cmd/shachar/verify_cmd.go`):**
   - In repo / stealth scope (`!*user && cfgErr == nil`):
     - Reuse the existing explicit stealth check (`stealth := cfg.Repo.Mode == config.RepoModeStealth` at `verify_cmd.go:80`) so uninitialized and `--user`-scoped repos under default `repo.mode = "auto"` are never misclassified as stealth.
     - Add `Warnings []verifyFinding` (`json:"warnings,omitempty"`) to `verifyPayload` (rendered as `warning [<check>]: <detail>`, never flipping `doc.OK` or exit status).
     - **Case A (`backend == "none"` or `""`):** If `stealth`, append non-fatal warning `{Check: "sandbox", Detail: "stealth mode is running with [worker.sandbox] backend = \"none\"; set backend = \"auto\" to confine workers"}`. If committed/homelab, emit nothing.
     - **Case B (any non-`none` backend):** Run `sandbox.ValidateHost(cfg.Worker.Sandbox, cfg.Server.Address, cfg.Server.TokenFile, layout.HomeDir, verifySandboxHost)`. On any error (missing `bwrap`/`sandbox-exec`/`command`, unsupported OS for `auto`, `proxy-only` without upstream proxy or targeting `shachar-server`, or `allow_credential_paths` unmasking `server.token`), append fatal `{Check: "sandbox", Detail: err.Error()}` to `findings`, causing `refused [sandbox]: ...`, `doc.OK = false`, and exit `1` (`exitDrift`).

3. **Startup warning on `loop` / `serve` / `attach` (`cmd/shachar/conduct.go:91-94`):**
   - In `runConduct` (shared by `loop`, `serve`, and `attach`), gate on explicit stealth mode (`cfg.Repo.Mode == config.RepoModeStealth`, which `shachar init --stealth` always writes — avoiding false warnings on uninitialized or `repo.mode = "auto"` repos and keeping all existing `conduct_test.go` assertions silent and green). When `cfg.Repo.Mode == config.RepoModeStealth` and `cfg.Worker.Sandbox.Backend` is `""` or `"none"`, write one line to `stderr`:
     `shachar: warning: stealth mode running with [worker.sandbox] backend = "none"; set backend = "auto" to confine workers\n`

---

## 4. Load-Bearing Assumptions

1. **`bwrap` supports `--perms 0700` (bubblewrap >= 0.5.0):** Shipped by default in Ubuntu 22.04+, Debian 12+, Fedora 35+, RHEL 9+, and Arch. If an environment ships bubblewrap < 0.5.0, `bwrap` exits non-zero on `--perms` (fails closed, never silently runs unconfined).
2. **`bwrap --unshare-net` configures loopback `lo` (`127.0.0.1`) UP:** Built into upstream bubblewrap (`loopback_setup()`). Required for `_sandbox-proxy-bridge` to bind `127.0.0.1:0` inside the isolated netns.
3. **Seatbelt `(allow network-outbound (remote ip "localhost:<port>"))` is honored on supported macOS versions:** Standard SBPL port-qualified loopback rule; closing `localhost:*` relies on this rule matching IPv4 `127.0.0.1:<port>`.
4. **Workers only need `StateRunDir` and `SchedulerRunDir` under `<StateDir>`:** Verified across `report`, `pr`, `done`, `blocked`, `exhausted`, `ask`, and `molecule` (once `molecule` switches from `LoadBoard` to `LoadRun(SchedulerRunID)`). If a future worker subcommand scans all runs, it would need an explicit host-side mediation path.
5. **Active harness auth stays readable for the configured harness:** Cross-harness masking masks all other harnesses' auth paths while keeping the active harness's auth readable (e.g., `~/.pi/agent/auth.json` for `pi`).

---

## 5. Blast Radius & Rollback Plan

- **Deploy / rollout sequence (expand-safe):**
  1. Merge config schema & worker CLI resilience (`T1`, `T2b`) first — purely additive; zero runtime change when `backend = "none"`.
  2. Merge proxy relay + hardened `bwrap`/`seatbelt` backends + `worker` wiring (`T2a`, `T3`, `T4a`).
  3. Merge stealth onboarding, `verify` sandbox checks, and startup warnings (`T4b`) + docs (`T5`).
- **Affected users:**
  - Committed/homelab users (`backend = "none"`): **zero impact**.
  - Existing sandboxed users relying on `~/.aws`/`~/.config/gcloud`/`~/.azure`/`otlp.env`: must add explicit read-only entries to local-only `[worker.sandbox] allow_credential_paths`.
  - Existing macOS `proxy-only` users without an upstream proxy: fail closed until `[worker.sandbox] proxy` or `HTTPS_PROXY`/`HTTP_PROXY` is set (or `network = "full"`).
- **Rollback path:**
  - Operator-level immediate mitigation: set `[worker.sandbox] backend = "none"` or add specific read-only paths to `allow_credential_paths` in `~/.shachar/repos/<key>/config.toml`.
  - Release-level rollback: revert binary to prior tag; no on-disk state or config format migration is irreversible (unknown keys in `config.toml` would only need removal if downgrading after explicitly adding `proxy` or `allow_credential_paths`).

---

## 6. Testing Strategy (Aligned with `docs/testing.md`)

All tests verify observable behavioral contracts through public APIs and live loopback sockets, with zero prose, static-config-inventory, or private-internal assertions:

- **Portable unit & contract tests (run on every OS/CI runner, zero `bwrap`/`sandbox-exec` dependency):**
  - `internal/config`: local-only refusal of `worker.sandbox.proxy` and `worker.sandbox.allow_credential_paths` in `.agents/scheduler.toml`; validation of valid/invalid proxy URLs (and non-leakage of userinfo in errors), bare `~`/relative path refusals; `LoadWithOptions{TolerateUnreadableHome: true}` tolerating `0000`/permission-denied home config while still refusing symlinks/bad TOML/committed violations.
  - `internal/sandbox/proxy_test.go`: live loopback end-to-end TCP → UDS → host relay → mock upstream HTTP/CONNECT proxy test (verifying bidirectional byte streaming, `CONNECT` tunnel, proxy `Proxy-Authorization` preservation, `NO_PROXY` clearing, `https://` TLS upstream with test CA, clean shutdown/UDS cleanup, missing upstream refusal, and refusal of upstream targeting local `shachar-server` across `127.0.0.1`/`localhost`/`[::1]`).
  - `internal/sandbox/sandbox_test.go`: exact `bwrap` argv verification (`--unshare-pid`, `--unshare-ipc`, `--unshare-uts`, `--new-session`, `--perms 0700 --tmpfs ~/.shachar`, top-down `--perms 0700 --dir` ancestors before binds, narrow allowlist, expanded `sensitiveHome` + `XDG_CONFIG_HOME` + cross-harness auth + symlink target masking, `allow_credential_paths` RO after masks & `server.token` unmask refusal, `.git` `--ro-bind` after `ExtraRW` for linked worktree vs main checkout, and `proxy-only` `--unshare-net` + UDS bind + `_sandbox-proxy-bridge` argv); exact Seatbelt SBPL verification (rule ordering 1→9, `withResolved` symlink + non-existent prefix resolution, `file-read* file-write*` denies, RO-only `allow_credential_paths`, `.git` write-denies including `.lock` + regex, final `server.token` deny, and port-pinned `(remote ip "localhost:<port>")`).
  - `cmd/shachar`: worker CLI subcommands (`report`, `pr`, `done`, `ask`, `molecule`) succeeding when `~/.shachar/config.toml` is absent or unreadable (`0000`) and sibling runs exist; `_sandbox-proxy-bridge` live end-to-end child execution verifying rewritten `HTTP_PROXY`/`HTTPS_PROXY`/`ALL_PROXY`, cleared `NO_PROXY`, stripped `SHACHAR_SANDBOX_PROXY_USERINFO`, signal forwarding, and exit code propagation; `init --stealth` writing `backend = "auto"` when detected vs emitting warning when absent; `verify` warning (exit 0) on stealth `none` and failing (exit 1) on broken non-`none` backend; `loop`/`serve`/`attach` emitting one-line stderr warning on stealth `none`.
- **Optional live OS sandbox integration tests (`internal/sandbox/integration_test.go`):**
  - Cleanly skipped (`t.Skip`) ONLY when `bwrap` (Linux) or `sandbox-exec` (macOS) is absent or unprivileged user namespaces are disabled by host kernel/AppArmor.
  - When available, executes real commands inside `bwrap` / `sandbox-exec` proving: `~/.shachar/server.token` is unreadable, `StateRunDir` and `SchedulerRunDir` are writable with valid `0700` ancestors, `.git/config` and `<wt>/.git` reject writes/renames, `allow_credential_paths` is readable but rejects writes, and `proxy-only` blocks direct external/loopback connections while reaching the mock upstream proxy through the relay (intercepting `_sandbox-proxy-bridge` in `TestMain` via `RunTCPToUDSBridge` + `Host.Executable` inside `internal/sandbox`, and exercising the real `shachar` binary end-to-end in `cmd/shachar/sandbox_proxy_bridge_test.go`).
