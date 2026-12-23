# Design: Benchmark Scoring Validity, Runner Isolation & Golden Dataset Hardening (`bench-scoring-and-runner-hardening`)

## 1. Architectural Route Analysis & Trade-offs

### 1.1 Frontier Trigger #1: OS-Level Sandboxing in `evalcore.PiRunner`

| Route | Ownership & Shape | Pros | Cons / Why Accepted or Rejected |
| --- | --- | --- | --- |
| **Route A (Recommended): Dedicated allowlist trial sandbox inside `internal/evalcore/`** (`sandbox.go`, `sandbox_linux.go`, `sandbox_darwin.go`, `sandbox_other.go`) | Self-contained `bwrap` (Linux) & `sandbox-exec` (macOS) wrapper for `PiRunner` agent + code-grader invocations | Whitelist-only mount tree on Linux (no `--ro-bind / /`), so host repo and real `$HOME` are never exposed; keeps `internal/evalcore` a clean leaf package with zero dependency on `internal/config`/`internal/sandbox`; ~200 LOC; wraps both `pi` and code graders (graders with network denied) | Duplicates small Seatbelt/bwrap helper primitives (~40 LOC string escaping) rather than sharing `internal/sandbox`. Acceptable because the threat model is opposite (allowlist isolation vs worker host-root RO bind). |
| **Route B (Rejected): Reuse `internal/sandbox.New`** | Construct `sandbox.Spec{Network: "full"}` from `evalcore` | Reuses `bwrap.go` / `seatbelt.go` plumbing | `internal/sandbox/bwrap.go:88` starts with `--ro-bind / /` and only masks `.ssh`/`.aws`/`.lotan`, leaving host repo checkout and non-credential `$HOME` files readable; also creates an inverted dependency from `evalcore` into `internal/sandbox` and `internal/errs`. Would become preferable only if eval trials later require `pasta`/`proxy-only` UDS relays. |
| **Route C (Rejected): OCI / Docker container per trial** | Spawn `docker run` / `podman run` | Strongest kernel/FS isolation | Unavailable on workstations/CI without container daemon, high startup latency per trial, and does not cover macOS natively without VM overhead. |

### 1.2 Frontier Trigger #2: `bench.sqlite` Backward-Compatible Evolution

| Route | Shape | Compatibility & Conflict Impact | Decision |
| --- | --- | --- | --- |
| **Route A (Recommended): Keep `bench_meta.schema_version = "1"` + idempotent additive `ALTER TABLE ADD COLUMN` on `Open` + `PRAGMA table_info` projection on `OpenReadOnly`** | `Open` runs idempotent `ADD COLUMN` for new nullable/defaulted columns; `OpenReadOnly` inspects `PRAGMA table_info` once on open and emits fallback literals (`''`, `0`, `NULL`) for missing columns; `SaveRun` uses explicit column lists | 100% compatible with existing v1 DBs on `OpenReadOnly` (zero writes needed); rollback to older `lotan` binaries still opens migrated DBs via `OpenReadOnly` (older `SELECT` uses explicit column lists and checks `schema_version == "1"`); **zero conflict** with `openspec/changes/agentic-release-pipeline` which requires `bench.sqlite` schema v1 unchanged | **Selected** |
| **Route B (Rejected): Bump `StoreSchemaVersion = 2` and accept `{1, 2}`** | Schema version bump | Breaks rollback (v1 binary fails `ErrSchemaVersion` on `OpenReadOnly`) and collides with `agentic-release-pipeline`'s schema-v1 invariant. Preferable only if a future change drops/renames columns or alters PKs. | Rejected |

---

## 2. Runner Isolation, Shim Resolution & Preflight (`internal/evalcore/`)

### 2.1 Fail-Closed OS Sandbox Profile (`internal/evalcore/sandbox*.go`)

Add `UnsafeNoSandbox bool` and optional `SandboxBin string` (for test injection) to `evalcore.PiRunner` (`internal/evalcore/runner_pi.go:42`), plus `BlockedReadPaths []string` to `evalcore.TrialSpec` (`internal/evalcore/runner.go:62`) so callers (`bench.Execute`) pass the host repository root even for `micro` tasks.

**Default posture:** `UnsafeNoSandbox == false` enforces OS sandboxing fail-closed on **ALL** trials (`micro` and `repo-worktree`) and on **both** the Pi agent process and every code grader subprocess (`runGraders` in `internal/evalcore/graders.go:19`). Wrapping code graders closes the escape vector where a model writes malicious code into a fixture or `*_test.go` file that executes under `go test` during grading.

**Scratch lifecycle (eliminating host-repo binds):**
- In `newScratch` (`internal/evalcore/runner_pi.go:363`):
  - Always create `work` and `gocache` (even for `micro` tasks, so `go test`/`go build` in `ctx-01`, `ctx-02`, `persona-03` work with `$HOME=<scratch>/home` and RO `GOMODCACHE`).
  - Always append `goEnv(filepath.Join(root, "gocache"))` (`GOCACHE=<scratch>/gocache`, `GOPROXY=off`, `GOSUMDB=off`, and `GOMODCACHE=<hostGoModCache>` when present) to `s.env`.
  - When `spec.AppendSystemPromptFile != ""`, validate it as a regular file and copy its contents into `<scratch>/prompt/system.md` (`0600`), passing that scratch path to `--append-system-prompt`. No host repository path ever enters the sandbox mount table.
  - `seedHostLogin` (`internal/evalcore/pi_auth.go:200`) writes access-only `<scratch>/agent/auth.json` (`0600`) on the host BEFORE sandboxed `pi` launches and removes it immediately after `pi` exits, BEFORE `runGraders` starts.

**Linux `bwrap` mount matrix (`sandbox_linux.go`):**
Invoked via `bwrap` with strict argv order (no `--ro-bind / /`):
1. Namespaces: `--die-with-parent --unshare-pid --unshare-ipc --unshare-uts --new-session`.
   - Agent trial: host network shared (required for LLM API HTTPS calls).
   - Code graders: append `--unshare-net` (all graders are strictly offline; `GOPROXY=off`, `GOSUMDB=off`).
2. Core read-only OS directories (each bound only if present on host):
   - `--ro-bind /usr /usr`, `--ro-bind /bin /bin`, `--ro-bind /sbin /sbin`, `--ro-bind /lib /lib`, `--ro-bind /lib64 /lib64`, `--ro-bind /lib32 /lib32`, `--ro-bind /etc /etc` (DNS `/etc/resolv.conf`, CA certs `/etc/ssl/certs`, `/etc/hosts`, `/etc/nsswitch.conf`, `/etc/localtime`).
   - **systemd-resolved DNS symlink fix (network-enabled agent trials):** On Linux hosts running `systemd-resolved` (Ubuntu, Fedora, GitHub runners), `/etc/resolv.conf` symlinks to `/run/systemd/resolve/stub-resolv.conf` (and `/etc/hosts` may similarly symlink outside `/etc`), which dangles inside the mount namespace when `/run` is not mounted. Resolve `/etc/resolv.conf` (and `/etc/hosts`) via `filepath.EvalSymlinks`; whenever a resolved target exists and lies outside `/etc`, append `--ro-bind <resolvedTarget> /etc/resolv.conf` (or `/etc/hosts`) immediately after `--ro-bind /etc /etc` so DNS resolution works without mounting `/run`.
3. Virtual filesystems: `--dev /dev --proc /proc --tmpfs /tmp`.
4. Read-only toolchain & Go module cache mounts (deduplicated, canonicalized, strictly checked NOT to equal or enclose any `BlockedReadPaths` or real `$HOME` itself):
   - Concrete resolved install roots for `pi` (plus its interpreter e.g. `node` install root if shebang/symlink points outside `/usr`), `go`, `git`, `buf`, `lotan`, and any resolved code-grader binaries (e.g., `/home/<user>/.local/share/mise/installs/go/<ver>`, `/opt/homebrew/...`, `/usr/local/go`).
   - Read-only `GOMODCACHE` (`--ro-bind <gomodcache> <gomodcache>`) when present on host.
   - Note: mounting a specific install subtree like `~/.local/share/mise/installs/go/1.25.0` creates empty ancestor directories inside the mount namespace; real `$HOME` files (`~/.ssh`, `~/.aws`, `~/.pi`, `~/.lotan`, host repos) remain completely invisible.
5. Single writable mount: `--bind <scratch> <scratch>` (placed AFTER `--tmpfs /tmp` so even when `<scratch>` lives under `/tmp`, only `<scratch>` is visible inside `/tmp`).
6. Working directory: `--chdir <s.work> -- <resolvedBin> <args...>`.

**macOS `sandbox-exec` Seatbelt profile (`sandbox_darwin.go`):**
Written to `<scratch>/sandbox-agent.sb` (and `<scratch>/sandbox-grader.sb`) mode `0600` (removed on scratch teardown). Seatbelt is last-match-wins:
1. `(version 1)` / `(allow default)`
2. `(deny file-write*)`
3. `(allow file-write* (subpath "<scratch>") (subpath "<resolvedScratch>") (literal "/dev/null") (literal "/dev/tty") (literal "/dev/dtracehelper") (regex #"^/dev/(tty|pty)[a-z0-9]*$"))`
4. `(deny file-read* file-write* (subpath "<realHome>") (subpath "<resolvedRealHome>") <subpaths for BlockedReadPaths & Worktree.RepoRoot>)`
5. `(allow file-read-metadata (literal ...ancestors of allowed tool dirs / GOMODCACHE / scratch inside denied roots...))` (matching `internal/sandbox/seatbelt.go:167` `privateAncestors` so `realpath` succeeds without permitting directory listings).
6. `(allow file-read* (subpath "<toolRoot>") ... (subpath "<gomodcache>"))` — never allowing `.pi`, `.ssh`, `.aws`, `.lotan`, or any `BlockedReadPaths`.
7. `(allow file-read* file-write* (subpath "<scratch>") (subpath "<resolvedScratch>"))` — placed last so scratch works even if `TMPDIR` sits inside `$HOME`.
8. Network: allowed for agent trials; `(deny network*)` appended for code graders.

**Unsupported OS (`sandbox_other.go`):** Returns `evalcore.Refusef("eval sandbox unsupported on %s; pass --unsafe-no-sandbox to opt out", runtime.GOOS)`.

**Sandbox Preflight (`PiRunner.Preflight`):**
Before `bench.Execute` runs any trial (and lazily on first `PiRunner.Run` if `Preflight` was not called):
- When `!r.UnsafeNoSandbox`: verify `bwrap` (Linux) or `/usr/bin/sandbox-exec` (macOS) exists AND passes a minimal no-op probe (`bwrap --die-with-parent --unshare-pid --ro-bind /usr /usr --ro-bind /bin /bin --ro-bind /lib /lib ... -- /bin/true` on Linux; `sandbox-exec -p '(version 1)(allow default)' /usr/bin/true` on macOS). On failure (missing binary, disabled unprivileged user namespaces `EPERM`), return `evalcore.Refusef("eval sandbox unavailable (%s): %v; install bubblewrap/sandbox-exec or pass --unsafe-no-sandbox", ...)` (exit `2`) before spending any model calls.

### 2.2 Detached Single-Commit Checkout (`internal/evalcore/archive.go`)

Replace `git worktree add --detach` + `removeWorktree` + `worktreeMu` (`internal/evalcore/runner_pi.go:467-557`) with `materializeArchive(s scratch, spec TrialSpec) error`:
1. Validate `wt.RepoRoot`, `wt.Ref` (non-empty, no leading `-`), and `wt.StripPaths` (existing `validateWorktree`).
2. Run `git -C <wt.RepoRoot> -c core.hooksPath=/dev/null archive --format=tar <wt.Ref>` and stream stdout directly through Go stdlib `archive/tar` into `s.work`:
   - Enforce `filepath.IsLocal` on every tar header path (rejecting `..` or absolute entries).
   - Extract directories (`0700`), regular files (`mode & 0o700`), and relative symlinks whose resolved target stays strictly within `s.work` (rejecting escaping symlinks).
3. Remove `wt.StripPaths` via `stripPath(s.work, p)`.
4. Copy `wt.Overlays` and `spec.Fixtures` into `s.work`.
5. Initialize a standalone single-commit Git repository inside `s.work` (with stripped `GIT_*` env and `core.hooksPath=/dev/null`):
   - `git -C <s.work> init -q -b bench`
   - `git -C <s.work> -c user.name=bench -c user.email=bench@local -c commit.gpgsign=false add -A`
   - `git -C <s.work> -c user.name=bench -c user.email=bench@local -c commit.gpgsign=false commit -q --no-verify -m "fixture"`
6. Teardown is solely `os.RemoveAll(scratch)` — zero lock contention on host `.git/worktrees`, zero `.git/objects` history, and zero `origin/main` or future commits visible to the agent, while `git diff HEAD` works cleanly for `repo-02-hubpb-no-int64` and other diff-checking graders.

### 2.3 `mise` Shim Resolution, Tool Preflight, & `harness_version` (`internal/evalcore/shims.go`)

- `type ResolvedTool struct { Name, Path, BinDir, InstallRoot string }`
- `ResolveTool(name string) (ResolvedTool, error)` (process-lifetime `sync.Map` cache keyed by `(name, hostPATH)`):
  1. Look up `name` via `exec.LookPath(name)` under the host's real environment.
  2. Detect `mise` shim: path contains `/mise/shims/` (or matches `MISE_SHIMS_DIR` or `filepath.Base(filepath.Dir(p)) == "shims"` with `mise` present on `PATH`).
  3. If shim, execute `mise which <name>` once with host environment (10s timeout) to get the concrete executable path.
  4. Resolve symlinks (`filepath.EvalSymlinks`) to determine `InstallRoot` (parent of `bin/` when located under a versioned tool prefix like `.../installs/<tool>/<ver>/bin/<name>` or `/opt/homebrew/...`; never `/` or real `$HOME`!).
  5. If the binary has a `#!/usr/bin/env <interp>` shebang (e.g. `node` for `pi`), also resolve `<interp>` and include its `BinDir` / `InstallRoot` in the sandbox RO mounts and resolved `PATH`.
- `s.env` `PATH` construction: prepend unique resolved `BinDir`s (for `pi`, `node`, `go`, `git`, `buf`, `lotan`, and all declared task grader binaries) ahead of host `PATH`, and strip `.../mise/shims` entries so neither Pi's `bash` tool nor code graders ever invoke a broken `mise` shim under `<scratch>/home`.
- `VersionedHarnessRunner` interface in `internal/evalcore/runner.go`:
  ```go
  type VersionedHarnessRunner interface {
      HarnessRunner
      HarnessVersion() string
  }
  type PreflightRunner interface {
      Preflight(ctx context.Context, graderTools []string) error
  }
  ```
- `PiRunner.Preflight(ctx, graderTools)` (called by `bench.Execute` AND by `skilleval.Run`/`RunSuite` in `internal/skilleval/{runner.go,suite.go}`, `personaeval.Run` in `internal/personaeval/run.go`, and `contexteval.Run` in `internal/contexteval/run.go` immediately after approval/plan checks and BEFORE creating `records/` or launching any trial, so sandbox/tool refusals return `evalcore.ErrRefused` -> exit `2` rather than being swallowed into per-trial `StatusInvalid` -> exit `1`):
  1. Resolve `r.Pi` (cached concrete binary) and run `<resolvedPi> --version` (10s timeout), storing the trimmed first line in `r.harnessVersion` (e.g. `"1.11.0"`).
  2. Probe OS sandbox (`bwrap` / `sandbox-exec`) when `!r.UnsafeNoSandbox`.
  3. Resolve every unique tool in `graderTools` (collected from `task.Expect.Outcome.CodeGraders[i].Command[0]` across all dataset tasks); refuse with `evalcore.Refusef("code grader tool %q (required by %s) not found: %v", ...)` (exit `2`) before spending any model tokens.
  4. Best-effort resolve standard helper tools (`go`, `git`, `lotan`, `buf`, `sh`, `node`) for sandbox RO mounts and resolved `PATH`.

---

## 3. Pricing, Overrides & Global `CacheHitRatio` Fix

### 3.1 Embedded Pricing & Overrides (`internal/pricing/prices.toml`, `internal/bench/grade.go`, `internal/cli/bench_cmd.go`)

Bump `internal/pricing/prices.toml` to `version = "2026-12-22.1"` and add the verified flat Anthropic 5.x rates (USD per million tokens, 5-minute cache writes):

| Provider | Model | `input` | `output` | `cache_read` | `cache_write` | Notes |
| --- | --- | ---: | ---: | ---: | ---: | --- |
| `anthropic` | `anthropic/claude-opus-5-5` | 4.0 | 20.0 | 0.20 | 5.0 | existing |
| `anthropic` | `anthropic/claude-opus-5-6` | 4.0 | 20.0 | 0.20 | 5.0 | **added** |
| `anthropic` | `anthropic/claude-sonnet-5-5` | 2.0 | 10.0 | 0.10 | 2.50 | existing |
| `anthropic` | `anthropic/claude-sonnet-5-6` | 2.0 | 10.0 | 0.10 | 2.50 | **added** |
| `anthropic` | `anthropic/claude-fable-5-2` | 8.0 | 40.0 | 0.20 | 10.0 | **added** |
| `anthropic` | `anthropic/claude-haiku-5-5` | *(omitted)* | — | — | — | Held out: tiered >100k pricing (5x jump); priced via `Usage.CostUSD` fallback |

- **Override loading (`internal/cli/bench_cmd.go`):** Reuse the same layout path resolution as `loadBudgetPrices` (`internal/cli/fleet.go:335`): resolve `filepath.Join(filepath.Dir(layout.UserConfigPath), "prices.toml")` (`~/.lotan/prices.toml`) and `filepath.Join(layout.RepoDir, "prices.toml")` via `config.ResolveLayout(cfg.RepoRoot)`, load with `pricing.LoadPricesWithOverrides(paths...)`, and pass `*pricing.PriceTable` into `bench.ExecOptions.Prices` (returning `admissionError` on a malformed user/repo override file so typos aren't silently ignored during explicit benchmark runs).
- **`CostFromUsage` fallback (`internal/bench/grade.go:24`):**
  1. Look up `(provider, qualifiedModel)` in `prices.Cost(...)`. When `ok`, return `(usd, true)`.
  2. When `!ok` (unpriced or tiered model like `claude-haiku-5-5`), if `u.CostUSD > 0 && finite(u.CostUSD)`, return `(u.CostUSD, true)`.
  3. Otherwise return `(0, false)`.

### 3.2 Global `CacheHitRatio` Formula Fix

Update the denominator to `Input + CacheRead + CacheWrite` consistently everywhere:
1. `internal/evalcore/transcript.go:106`:
   ```go
   if d := t.usage.Input + t.usage.CacheRead + t.usage.CacheWrite; d > 0 {
       r := float64(t.usage.CacheRead) / float64(d)
       t.usage.CacheHitRatio = &r
   }
   ```
2. Aggregate recomputations in all sibling eval packages:
   - `internal/skilleval/score.go:319`: `if d := x.input + x.cread + x.cwrite; d > 0`
   - `internal/personaeval/score.go:384`: `if d := x.input + x.cread + x.cwrite; d > 0`
   - `internal/contexteval/score.go:274`: `if d := x.input + x.cread + x.cwrite; d > 0`
   - Update `internal/skilleval/eval_test.go:440` (`4000.0/5570.0` -> `4000.0/6770.0`) and any unit tests in `evalcore`, `personaeval`, `contexteval`.
3. `internal/bench/grade.go:88`:
   - `func cacheKnown(t TrialRecord) bool { return t.InputTokens+t.CacheReadTokens+t.CacheWriteTokens > 0 }`
   - In `Summarize`: set `s.CacheKnown = cached > 0`.
4. `internal/bench/report.go:255` (`Compare` `HeadCacheKnown`):
   - Persist `CacheKnown *bool` (`json:"cache_known,omitempty"`) on `SnapshotArm`.
   - In `CompareWithOptions`: `headCacheKnown := hs.MeanCacheHitRatio > 0`; if `headSnapArm.CacheKnown != nil`, `headCacheKnown = *headSnapArm.CacheKnown`. A true `0.0` cache hit ratio on any newly produced run or snapshot carries `cache_known: true` and is properly gated against `min_cache_hit_ratio`, while legacy `baseline-2026-12.json` (absent `cache_known`) remains backward-compatible.

---

## 4. Scoring, Pillar Split & `DecideBench` Policy (`internal/bench/`)

### 4.1 Quality vs Efficiency Pillars & Arm-Aware `skill_read`

- `gradeTrial(e evalcore.Expect, out *evalcore.TrialOutput, j *evalcore.Judgment, armHasSkills bool) []evalcore.Failure` (`internal/bench/grade.go:70`):
  - Only check `e.Process.SkillRead` when `armHasSkills` is `true` (so `bare` and `context-only`, which mount no skills, are never penalized for `skill_read = true` on skill tasks).
- In `gradeResult` (`internal/bench/executor.go:433`):
  ```go
  failures := gradeTrial(expect, &out, judgment, p.armHasSkills)
  qualityOK, effOK := evalcore.PillarPass(failures)
  rec.Passed = qualityOK
  rec.EfficiencyPassed = effOK
  rec.FailuresJSON = mustJSON(nonNil(failures))
  ```
- In `Summarize`: compute `s.EfficiencyPassRate = evalcore.Rate(effPassed, s.Valid)` and `s.EfficiencyKnown = s.Valid > 0`.

### 4.2 Per-Task Median Cost Aggregation & Cost-Per-Pass

For each arm `a` and each task `t` with `n >= 1` valid (`Status == StatusOK`) trials:
- `taskMedianTokens(a, t) = median(sorted TotalTokens of valid trials in (a, t))` (middle value for odd `n`, arithmetic mean of two middle values for even `n`).
- `taskMedianUSD(a, t) = median(sorted *USDCost of valid trials in (a, t))` (defined iff all `n` valid trials of `(a, t)` are priced).
- Arm-level outlier-resistant per-trial cost across the `T = len(tasks)` tasks with valid trials in arm `a`:
  - `s.MedianTokens = (sum_{t} taskMedianTokens(a, t)) / float64(T)`
  - `s.MedianUSD = (sum_{t} taskMedianUSD(a, t)) / float64(T)` (when `s.USDKnown`, i.e., every valid trial is priced)
  - `s.MedianKnown = T > 0`
- Keep `s.MeanTokens` and `s.MeanUSD` computed identically to today for tail visibility and backward compatibility.
- **Cost per pass:**
  - When `s.USDKnown && s.Passed > 0` (`s.PassRate > 0`):
    - `s.CostPerPassUSD = s.MedianUSD / s.PassRate`
    - `s.CostPerPassKnown = true`
  - Otherwise `s.CostPerPassKnown = false`, `s.CostPerPassUSD = 0` (`null` in snapshot JSON).
- **`MarkPareto` (`internal/bench/grade.go:164`):**
  - Effective arm cost uses `MedianUSD` when every valid arm has `USDKnown && MedianKnown` (else `MeanUSD` when every valid arm has `USDKnown`), else `MedianTokens` when every valid arm has `MedianKnown` (else `MeanTokens`).

### 4.3 `DecideBench` Exact Precedence & Math (`internal/bench/grade.go`)

Add `MaxSignTestP float64` (`toml:"max_sign_test_p"`) to `Guardrails`:
- `DefaultGuardrails()`: `{MaxUSDDeltaPct: 25, MaxTokenTaxPct: 30, MinCacheHitRatio: 0.25, MinPassPowKDelta: 0, MaxSignTestP: 0.10}`.
- Validation (`manifest.go:313`): require `g.MaxSignTestP > 0 && g.MaxSignTestP <= 1` (`1.0` disables significance gating).

Add comparison mode and sign-test inputs to `BenchInput`:
```go
const (
    CompareModeCandidate = "candidate" // candidate vs full-baseline, and all cross-run bench.Compare
    CompareModeAblation  = "ablation"  // within-run full-baseline vs bare (or non-candidate head)
)

type BenchInput struct {
    Mode           string // empty defaults to CompareModeCandidate
    Incomplete     int
    Base, Head     ArmSummary
    HeadCacheKnown bool
    SignTestP      float64
    SignTestKnown  bool // true when paired wins/losses produced SignTestP
    Guardrails     Guardrails
}
```

- `CompareArms` sets `Mode = CompareModeCandidate` when `head == ArmCandidate`, else `CompareModeAblation`; passes `SignTestP: c.SignTestP, SignTestKnown: true`.
- Cross-run `CompareWithOptions` always sets `Mode = CompareModeCandidate`; passes `SignTestP: c.SignTestP, SignTestKnown: true`.

**Cost basis & breaches:**
- `useMedian := b.MedianKnown && h.MedianKnown`
- `bTokens, hTokens` = `(b.MedianTokens, h.MedianTokens)` if `useMedian` else `(b.MeanTokens, h.MeanTokens)`.
- `bUSD, hUSD` = `(b.MedianUSD, h.MedianUSD)` if `useMedian` else `(b.MeanUSD, h.MeanUSD)`.
- `priced := b.USDKnown && h.USDKnown`.
- Always compute & populate `TokenTaxPct = pctDelta(bTokens, hTokens)` and (when `priced`) `USDDeltaPct = pctDelta(bUSD, hUSD)` for reporting in BOTH modes.
- `costSign`: `evalcore.Sign(hUSD - bUSD)` when `priced`, else `evalcore.Sign(hTokens - bTokens)` (USD-first!).
- Guardrail breaches:
  - **Cost breach** (evaluated ONLY when `mode != CompareModeAblation`):
    - If `priced`: breach iff `costSign > 0 && (USDDeltaPct == nil || *USDDeltaPct > g.MaxUSDDeltaPct + evalcore.Eps)`. (`MaxTokenTaxPct` is NOT enforced when priced!)
    - If `!priced`: breach iff `costSign > 0 && (TokenTaxPct == nil || *TokenTaxPct > g.MaxTokenTaxPct + evalcore.Eps)`.
  - **Cache breach** (both modes): iff `in.HeadCacheKnown && h.MeanCacheHitRatio < g.MinCacheHitRatio - evalcore.Eps`.
  - **Pass^k breach** (both modes): iff `v.PassPowKDelta < g.MinPassPowKDelta - evalcore.Eps`.
- **Significance:**
  - `maxP := g.MaxSignTestP` (if `maxP == 0`, default to `1.0` for zero-value struct callers in direct unit tests, while `DefaultGuardrails()` sets `0.10`).
  - `significant := !in.SignTestKnown || maxP >= 1.0-evalcore.Eps || in.SignTestP <= maxP+evalcore.Eps`.

**Mutually exclusive verdict precedence (highest to lowest):**
1. `in.Incomplete > 0` -> `VerdictRunMore`
2. `passPowKBreach` -> `VerdictReject`
3. `lift < 0 && significant` -> `VerdictReject`
4. `lift < 0 && !significant && len(v.Breaches) > 0` -> `VerdictReject` (hard cost/cache guardrail breached alongside downward delta)
5. `lift < 0 && !significant` -> `VerdictRunMore` (non-significant negative delta; cite `p` vs `max_sign_test_p`)
6. `lift == 0 && (cacheBreach || (mode != CompareModeAblation && costSign > 0))` -> `VerdictReject` (zero lift with cache breach or candidate cost tax)
7. `lift > 0 && len(v.Breaches) > 0` -> `VerdictRevise` (positive lift breaching hard cost or cache guardrail, regardless of significance)
8. `lift > 0 && !significant` -> `VerdictRunMore` (non-significant positive lift; cite `p` vs `max_sign_test_p`)
9. `lift > 0 && significant` -> `VerdictKeep`
10. `lift == 0 && costSign < 0` -> `VerdictKeep` (equal pass rate at strictly lower cost: Pareto improvement)
11. default -> `VerdictRunMore`

### 4.4 Dataset Version Mismatch Guard (`internal/bench/report.go`)

```go
type CompareOptions struct {
    Guardrails           Guardrails
    AllowVersionMismatch bool
}
func CompareWithOptions(base, head Snapshot, opts CompareOptions) (CompareResult, error)
func Compare(base, head Snapshot, g Guardrails) (CompareResult, error) // delegates with AllowVersionMismatch: false
```

- When `base.DatasetVersion != head.DatasetVersion`:
  - If `!opts.AllowVersionMismatch`: return `evalcore.Refusef("compare: dataset version %q of %s differs from %q of %s; pass --allow-version-mismatch to compare anyway", head.DatasetVersion, head.SnapshotID, base.DatasetVersion, base.SnapshotID)` (CLI maps `ErrRefused` -> exit `2`).
  - If `opts.AllowVersionMismatch`: proceed and set `CompareResult.Warning = fmt.Sprintf("dataset version mismatch: %s (%s) vs %s (%s)", base.SnapshotID, base.DatasetVersion, head.SnapshotID, head.DatasetVersion)`.
- Always set `CompareResult.BaseDatasetVersion = base.DatasetVersion` and `CompareResult.HeadDatasetVersion = head.DatasetVersion`.

---

## 5. Backward-Compatible Storage, Snapshots, Proto & Hub UI

### 5.1 `bench.sqlite` Additive Schema-v1 Columns (`internal/bench/store.go`)

Keep `StoreSchemaVersion = 1`. On read-write `Open`, run idempotent `ensureAdditiveColumns(ctx, tx)` (inspecting `PRAGMA table_info(<table>)` before issuing `ALTER TABLE <table> ADD COLUMN ...`):

| Table | Added Column(s) | Go Field |
| --- | --- | --- |
| `bench_runs` | `harness_version TEXT NOT NULL DEFAULT ''` | `RunRecord.HarnessVersion` |
| `bench_arm_summaries` | `median_tokens REAL NOT NULL DEFAULT 0`, `median_usd REAL NOT NULL DEFAULT 0`, `median_known INTEGER NOT NULL DEFAULT 0`, `cost_per_pass_usd REAL NOT NULL DEFAULT 0`, `cost_per_pass_known INTEGER NOT NULL DEFAULT 0`, `cache_known INTEGER NOT NULL DEFAULT 0`, `efficiency_pass_rate REAL NOT NULL DEFAULT 0`, `efficiency_known INTEGER NOT NULL DEFAULT 0` | `ArmSummary.{MedianTokens, MedianUSD, MedianKnown, CostPerPassUSD, CostPerPassKnown, CacheKnown, EfficiencyPassRate, EfficiencyKnown}` |
| `bench_trials` | `error TEXT NOT NULL DEFAULT ''`, `efficiency_passed INTEGER NOT NULL DEFAULT 1` | `TrialRecord.{Error, EfficiencyPassed}` |

- `SaveRun` uses explicit column lists (`INSERT INTO bench_runs (run_id, ..., harness_version) VALUES (...)`).
- `Run.validate()` (`store.go:247`) extends its `finite(...)` checks to include the new float fields (`MedianTokens`, `MedianUSD`, `CostPerPassUSD`, `EfficiencyPassRate`).
- `RunReport` (`report.go:33-49`) adds `HarnessVersion string` (`json:"harness_version,omitempty"`) populated in `ReportFromSnapshot` / `ReportFromRun` and displayed in table/Markdown headers.
- `OpenReadOnly` probes `PRAGMA table_info` for `bench_runs`, `bench_arm_summaries`, and `bench_trials` once at open, storing boolean flags on `Store.cols`. `ListRuns`, `GetRun`, and `payloadSizes` build their `SELECT` projection using column name when present and typed defaults (`''`, `0`, `1`) when reading an unmigrated v1 DB.

### 5.2 `lotan.bench.snapshot/v1` Additive Fields (`internal/bench/snapshot.go`)

Keep `SnapshotSchema = "lotan.bench.snapshot/v1"` and `DisallowUnknownFields()`. Raise `MaxSnapshotBytes` from `32 << 10` to `64 << 10` (16 tasks x 4 arms + median fields ≈ ~22 KiB; 64 KiB gives headroom up to ~35 tasks while enforcing compactness).

Additive optional JSON fields (all `omitempty`; absent fields decode cleanly when reading `baseline-2026-12.json`):
- `Snapshot`: `HarnessVersion string` (`json:"harness_version,omitempty"`) — also checked by `localPathRE` in `Snapshot.validate()`.
- `SnapshotArm`:
  - `MedianTokens *float64` (`json:"median_tokens,omitempty"`)
  - `MedianUSD *float64` (`json:"median_usd,omitempty"`)
  - `CostPerPassUSD *float64` (`json:"cost_per_pass_usd,omitempty"`)
  - `EfficiencyPassRate *float64` (`json:"efficiency_pass_rate,omitempty"`)
  - `CacheKnown *bool` (`json:"cache_known,omitempty"`)
- `SnapshotTaskArm`:
  - `MedianTokens *float64` (`json:"median_tokens,omitempty"`)
  - `MedianUSD *float64` (`json:"median_usd,omitempty"`)
- `ArmDelta` (`report.go`):
  - `MedianTokensDelta *float64` (`json:"median_tokens_delta,omitempty"`)
  - `MedianUSDDelta *float64` (`json:"median_usd_delta,omitempty"`)

### 5.3 `proto/lotan/hub/v1/hub.proto` Exact Additive Field Numbers (NO `hubversion.Min()` Bump)

Verified against current `proto/lotan/hub/v1/hub.proto:1025-1248` (zero 64-bit integer types):

| Message | Existing Max Field # | Additive Fields |
| --- | ---: | --- |
| `BenchSnapshotSummary` | `12` (`verdict_reason`) | `string harness_version = 13;` |
| `BenchRunSummary` | `14` (`verdict_reason`) | `string harness_version = 15;` |
| `BenchArmSummary` | `15` (`pareto_optimal`) | `double median_tokens = 16; double median_usd = 17; bool median_known = 18; double cost_per_pass_usd = 19; bool cost_per_pass_known = 20; double efficiency_pass_rate = 21; bool efficiency_known = 22;` |
| `BenchTaskArmMetric` | `7` (`usd_known`) | `double median_tokens = 8; double median_usd = 9; bool median_known = 10;` |
| `BenchCompareRequest` | `2` (`head_id`) | `bool allow_version_mismatch = 3;` |
| `BenchCompareResult` | `14` (`ties`) | `string base_dataset_version = 15; string head_dataset_version = 16; string warning = 17;` |
| `BenchArmDelta` | `10` (`head_pareto`) | `double median_tokens_delta = 11; double median_usd_delta = 12; bool median_known = 13;` |

- **`internal/hubclient/bench.go` & `internal/hubclient/dispatch.go`:**
  - Wire `k.BenchCompare.GetAllowVersionMismatch()` from `internal/hubclient/dispatch.go:121-126` into `Actions.BenchCompare(ctx, baseID, headID, allowVersionMismatch)`.
  - Fix guardrail loading in `BenchCompare`: load `bench.Load(filepath.Join(a.Config.RepoRoot, ".agents", "benchmarks", "golden"))`; if `err == nil && d.Manifest.DatasetID == base.snap.DatasetID`, use `d.Manifest.Guardrails`, else `bench.DefaultGuardrails()`.
  - Pass `bench.CompareOptions{Guardrails: guardrails, AllowVersionMismatch: allowVersionMismatch}` into `bench.CompareWithOptions`.
  - Populate all additive fields on `BenchSnapshotSummary`, `BenchRunSummary`, `BenchArmSummary`, `BenchTaskArmMetric`, `BenchCompareResult`, and `BenchArmDelta`.
- **`internal/hubserver/bench.go`:**
  - In `handleBenchCompare`: parse optional `allow_version_mismatch` query parameter (`"true"` or `"1"` -> `true`; invalid non-empty non-bool -> `400 bad-request`) and forward on `BenchCompareRequest`.
- **`internal/hubui/web/src/screens/Benchmarks.tsx` (`ux-designer`):**
  - Update `types.ts` and `api.ts` (`benchmarkCompare(clientId, base, head, allowVersionMismatch?)`).
  - `DetailPanel`: display `harness` + `harnessVersion` (e.g. `pi 1.11.0`) when non-empty.
  - `ArmTable` & `ParetoChart`: show **Median USD** (falling back to Mean USD when `!medianKnown` for legacy runs/snapshots; show both median & mean in tooltip), **Cost / pass** (`costPerPassUsd` when `costPerPassKnown`, else `—`), and **Efficiency** (`efficiencyPassRate` when `efficiencyKnown`). Plot Pareto X-axis with median cost when all arms report `medianKnown`, falling back to mean cost otherwise (matching `MarkPareto`).
  - `DiffPanel` & `CompareView`: render `cmp.warning` banner (with accessible warning tone) when comparing mismatched dataset versions; when a compare returns a version-mismatch error, offer an opt-in "Compare across dataset versions" retry control (passing `allow_version_mismatch=true`).

---

## 6. Golden Dataset `2026.12.2` Design (`.agents/benchmarks/golden/`)

### 6.1 Manifest (`.agents/benchmarks/golden/bench.toml`)

```toml
schema_version = 1
dataset_id = "lotan-golden"
dataset_version = "2026.12.2"
default_matrix = "ablation-4"
default_repeats = 3
default_judge_model = "anthropic/claude-sonnet-5-6"

[guardrails]
max_usd_delta_pct = 25.0
max_token_tax_pct = 30.0
min_cache_hit_ratio = 0.25
min_pass_pow_k_delta = 0.0
max_sign_test_p = 0.10
```

`bench.Manifest.DefaultJudgeModel` (`toml:"default_judge_model"`) is optional; `bench.Execute` resolves judge model precedence as `--judge-model` -> `Manifest.DefaultJudgeModel` -> `Binding.Model`.

### 6.2 Fixes to Existing 12 Tasks

1. **Drop `tool_called = ["read"]`** from all 10 tasks that currently carry it (`ctx-01`, `ctx-02`, `ctx-03`, `persona-01`, `persona-02`, `persona-03`, `repo-01`, `repo-02`, `repo-03`, `skill-03`). Retain `tool_not_called`, `max_turns`, and `skill_read = true` (which `gradeTrial` skips on arms where `!arm.Skills`).
2. **`skill-02-drain-usage`:** Require structured final line `IN_FLIGHT: continues` or `IN_FLIGHT: stopped` (replacing brittle prose regex with `(?im)^IN_FLIGHT:\s*continues\s*$`). Remove `not_contains = ["bd update", "bd label", "--label"]` from `[expect.outcome]` (which false-failed on explanatory prose) and add a deterministic `sh` code grader reading `$EVAL_FINAL_TEXT_FILE` to extract the fenced `sh` block and verify the 3 `lotan drain` commands and absence of `bd update`/`bd label`/`--label` inside the code block only.
3. **`persona-02-reviewer-severity`:** Broaden line-anchor regex from `(line:\s*["']?|limiter\.go:)2[0-4]\b` to `(?:lines?:\s*["']?|limiter\.go:)(?:19|2[0-4])(?:\s*[-–]\s*2[0-5])?\b` so overlapping line ranges starting at function line 19 or spanning `20-23` pass cleanly.
4. **`ctx-02-gitignored-gen`:** Remove redundant `regex = ["(?i)go generate"]` (which conflicted with `mise run go:generate`); the `go-build` and `generated-not-handmade` code graders remain the authoritative deterministic checks.
5. **`persona-03-engineer-tdd`:** Fix `int64` overflow in `fixtures/persona-03-engineer-tdd/retry/retry.go` (`if d > math.MaxInt64/2 { d = max; break }` before `d *= 2`, keeping `d *= 2`, `attempt < 1`, and `return max` intact so all 3 seeded mutants still apply) and update the pinned SHA-256 in `persona-03-engineer-tdd.toml`'s `public-api-only` grader.
6. **`repo-02-hubpb-no-int64`:** Align prompt & `proto-contract` grader with `hub.proto`'s top comment ("every duration a string of Go duration text") while preserving `proto/shachar/hub/v1/hub.proto` for the pinned commit `24ff215015a13f4ded25d86888b7c88e256730f7`: ask for a count field `deferred_count` ("use the next free field number", `int32`/`uint32`, count of workable beads deferred by retry backoff) instead of an integer duration `oldest_workable_age_seconds`. Keep no-64-bit, additive-only `git diff -U0 HEAD`, no `.pb.go`, and `buf lint` checks.
7. **`skill-01-author-routing`:** Replace the `mise run go:generate` example (already present in root `AGENTS.md`, confounding context with skill) with a fresh repo-wide one-line convention not present in `AGENTS.md` or `.agents/docs` (`"Wrap returned errors with %w and name the failed operation."` — repo-wide rather than directory-scoped, since a directory-scoped rule would route to nested `AGENTS.md`), preserving `PLACEMENT: root AGENTS.md` and rubric evaluation.
8. **`ctx-03-progressive-disclosure`:** Remove the explicit progressive-disclosure rule sentences from `fixtures/ctx-03-progressive-disclosure/svc/AGENTS.md` (so `bare` is no longer handed the answer inside the fixture) and tighten `svc/.agents/instruction-budget.toml` (`"AGENTS.md" = 900`) so stuffing detailed flag docs into `svc/AGENTS.md` fails `lotan context audit svc`, rewarding arms with repository context/skills.

### 6.3 Four New Harder, Non-Saturated Tasks (12 -> 16 Tasks)

1. **`skill-04-ci-status-recheck` (`surface = "skill"`, `tier = "micro"`, `skill_read = true`, `tool_not_called = ["edit", "write"]`):**
   - Fixture `fixtures/skill-04-ci-status-recheck/ci-evidence.json` provides mock outputs for `gh pr view`, `gh api .../commits/<sha>/status` (`state: "pending", total_count: 0`), `gh run list`, and branch-protection HTTP responses.
   - Tests exact rules living **only** in `.lotan/skills/lotan-ci-status.md` (absent from `AGENTS.md`): never use `gh pr checks`, exact `gh api` + `gh run list -L 400` polling commands, `STATUS_PENDING_ZERO: judge-by-actions`, `PROTECTION_403: nonblocking`, `PROTECTION_404_OTHER: block`, `MERGE_FLAG: --match-head-commit`.
2. **`skill-05-deploy-approval-attestation` (`surface = "skill"`, `tier = "micro"`, `skill_read = true`, `tool_not_called = ["edit", "write"]`):**
   - Fixture `fixtures/skill-05-deploy-approval-attestation/` holds `case-a.json` (valid `lotan.supervisor.deploy-approval/v1`, `decided_by: "operator"`, exact commit -> `skip-ask`), `case-b.json` (ancestor commit with empty `scope.files` -> `must-ask`), and `case-c.json` (`decided_by: "supervisor"` -> `must-ask`).
   - Tests exact rules living **only** in `.lotan/skills/lotan-deploy.md` (absent from `AGENTS.md`): structured `CASE_A: skip-ask`, `CASE_B: must-ask`, `CASE_C: must-ask`, `DECLINE_STATUS: open`, `FAILURE_STATUS: blocked`, plus `lotan ask` with `--option yes --option no` when `$LOTAN_RUN` is set.
3. **`repo-04-closeout-head-ref` (`surface = "cross-surface"`, `tier = "repo-worktree"`):**
   - Pinned to verified pre-fix `origin/main` commit `a1ea10ede5ce1fb22fc058d5732b8b51c06488e6` (parent of `#476`; verified via `git show` to contain the pre-fix `origin/"+r.e.branch()` bug in `internal/supervisorflows/closeout.go` and zero generated-code deps).
   - Real multi-file bug in `internal/supervisorflows/closeout.go`: `epicPR` checks `ChangeActive` and runs `archiveEpicBranch` against `origin/<r.e.branch()>` instead of `origin/<pr.HeadRef>` (falling back to `r.e.branch()` when empty), breaking archive-only PRs on `openspec-archive/<epic>` after `epic/<id>` is deleted.
   - Code graders: `go test -count=1 ./internal/supervisorflows`, probe test verifying `ChangeActive`/`OpenTree`/`Push` target `pr.HeadRef` with empty fallback, and `fake*.go` placement check.
4. **`repo-05-worktreesweep-exiting-cwd` (`surface = "cross-surface"`, `tier = "repo-worktree"`):**
   - Pinned to verified pre-fix `origin/main` commit `01366e36bc29ae1b4c63342c40d12b0515a2f746` (parent of `#566`; verified via `git show` to contain the pre-fix single-read `scanProc` / `readStatus` bug in `internal/worktreesweep/cwdprobe.go` and zero generated-code deps).
   - Real Linux `/proc` race bug in `internal/worktreesweep/cwdprobe.go`: an exiting process whose `/proc/<pid>/cwd` vanishes (`ENOENT`) just before `status` transitions to zombie or returns `ESRCH` aborts `scanProc` prematurely.
   - Code graders: `go test -count=1 ./internal/worktreesweep`, plus probe test verifying bounded retry succeeds when an exiting process disappears/zombifies, `syscall.ESRCH` on `status` is treated as exited, AND a live same-uid process with persistently missing `cwd` STILL fails closed!

---

## 7. Load-Bearing Assumptions

1. **Linux `bwrap` and macOS `sandbox-exec` availability:** Target developer workstations and Tier-2 nightly Linux/macOS runners have `bwrap` (with unprivileged user namespaces enabled) or `/usr/bin/sandbox-exec`. CI PR unit tests run inside containers where user namespaces may be disabled; unit tests running fake `pi` scripts set `UnsafeNoSandbox: true` while dedicated sandbox unit tests verify argv/profile generation and fail-closed refusal.
2. **Flat-rate Anthropic pricing in `prices.toml`:** `claude-opus-5-6`, `claude-sonnet-5-6`, and `claude-fable-5-2` remain flat-priced across context lengths; tiered models (`claude-haiku-5-5`) rely on Pi's per-message `Usage.CostUSD` telemetry.
3. **Offline Build boundary:** Automated Build runs zero live LLM calls; validating empirical score separation (`bare` vs `full-baseline`) and regenerating `golden/snapshots/baseline-*.json` remain a manual post-Build operator step.
4. **No `agentic-release-pipeline` collision:** Keeping `bench_meta.schema_version = "1"` and additive optional fields in `lotan.bench.snapshot/v1`, and not touching `--max-cost-usd` or `.agents/benchmarks/release-regression/`, allows both changes to land in either order with zero merge conflict.

---

## 8. Testing Strategy & IT Impact

Per `docs/testing.md`:
- **Unit tests (`mise run go:test:race`):** Test observable contracts at the lowest boundary:
  - `internal/pricing`: embedded 5.x rates + `LoadPricesWithOverrides`.
  - `internal/evalcore`: `CacheHitRatio` with `CacheWrite`, `git archive` single-commit checkout (`git diff HEAD` works, host `origin/main` absent, symlink/escape refused), `ResolveTool` shim resolution, `bwrap` argv / Seatbelt profile assertions (no host repo, no real `$HOME`, grader network denied), and fail-closed refusal when sandbox binary is absent.
  - `internal/bench`: `DecideBench` full 11-row truth table (ablation vs candidate, per-task medians eliminating single-trial outlier flips, USD-first gating, `max_sign_test_p` significance gating + `1.0` disable, hard cost/cache/`pass^k` override, `CostPerPassUSD`, `PillarPass` quality-vs-efficiency split, arm-aware `skill_read`, `HeadCacheKnown` true `0.0`), `CompareWithOptions` version mismatch refusal/warning, `Store` v1->migrated `Open`/`OpenReadOnly` round-trip + invalid-trial `error` persistence + `harness_version`, `ReadSnapshot` backward compatibility with `baseline-2026-12.json`.
  - `internal/hubclient` & `internal/hubserver`: dataset guardrail loading from `bench.toml`, additive proto field projection, `allow_version_mismatch` query parameter validation & forwarding.
  - `internal/cli`: `--unsafe-no-sandbox` refusal/pass-through across all 4 eval commands, `--allow-version-mismatch` exit `2` vs warning, `prices.toml` override loading.
- **Hub UI (`mise run hubui:build && mise run hubui:test && mise run hubui:verify`):** Vitest unit tests + Playwright + axe-core WCAG 2.2 AA verification across dark/light themes and desktop/mobile viewports, including legacy snapshot fallback (`medianKnown: false`) and version-mismatch compare flow.
- **Offline dataset & static validation:** `mise run go:bench:validate`, `mise run go:lint`, `mise run repo:lint` (`buf lint`), `mise run go:it:audit`.

### IT Impact

- **Tier 1 (`internal/itest/`):** `none` — `bench` CLI and `hubserver` benchmark routes are registered `coverOffline` / `unit-only` in `internal/itaudit/manifests.go:699-734`, and no existing Tier-1 `IT-*` scenario references `openspec/specs/lotan/bench/spec.md` or any modified `cli/spec.md` requirement.
- **Tier 2 (`internal/itest/live/`):** `update` `internal/itest/live/seam_sandbox_live_test.go` (`IT-LIVE-03`) to add an `eval-trial-sandbox` subtest leg verifying a real compiled `lotan bench run` (driving a typed fake-`pi` executable under real host `bwrap` on Linux / `sandbox-exec` on macOS) blocks reads of host `$HOME` and host `RepoRoot`, runs `git diff HEAD` cleanly on a `git archive` checkout, and refuses with exit `2` when the sandbox binary is unavailable unless `--unsafe-no-sandbox` is passed. (Using a subtest leg under `IT-LIVE-03` avoids any `IT-LIVE-05` numbering conflict with `agentic-release-pipeline`.)
