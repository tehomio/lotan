# Design: Deterministic Supervisor Flows (`deterministic-supervisor-flows`)

## Architecture & Component Diagram

```
                        +---------------------------------------+
                        |          lotan-server Hub             |
                        |  HubService.Connect (client relay)    |
                        |   + ClearExhausted / DrainAdd /       |
                        |     KillPane                          |
                        |  HubService.SupervisorConnect         |
                        |  HTTP /api/v1/clients/{id}/           |
                        |   clear-exhausted | drain-add |       |
                        |   kill-pane                           |
                        +---------+-------------------+---------+
                                  ^                   ^
          Outbound gRPC (clients) |                   | Outbound gRPC (supervisor)
                                  |                   |
+---------------------------------+--+    +-----------+------------------------------+
| Remote/Local `lotan loop`          |    | `lotan supervisor run`                   |
| internal/hubclient/actions.go      |    | internal/supervisorrun.Runner            |
| - ClearExhausted(run, reason)      |    |   |                                      |
| - DrainAdd(bead)                   |    |   +-- FlowRegistry (internal/            |
| - KillPane(run, pane)              |    |       supervisorflows)                   |
+------------------------------------+    |       1. CloseoutFlow   (closeout.go)    |
                                          |       2. RenovateFlow   (renovate.go)    |
+------------------------------------+    |       3. UnblockFlow    (unblock.go)     |
| External Alerts Feed (zaphon /     |<---|       4. SelfRelease    (self_release.go)|
| generic HTTP or command)           |    |       5. AlertsFlow     (alerts.go)      |
| lotan.supervisor.alerts.feed/v1    |    |       6. DeployFlow     (deploy.go)      |
+------------------------------------+    |            |               |             |
                                          |            |               | exceptions  |
+------------------------------------+    |            v               v only        |
| GitHub / GHES (`gh` CLI)           |<---|  +------------------+  +--------------+  |
| (merge --match-head-commit, edit,  |    |  | internal/        |  | HarnessDriver|  |
|  files, close/reopen, release)     |    |  | supervisorforge  |  | (Pi RPC LLM) |  |
+------------------------------------+    |  | (NOT internal/   |  +--------------+  |
                                          |  |  forge!)         |                    |
                                          |  +------------------+                    |
                                          +------------------------------------------+
```

### Route Trade-offs Considered

1. **Recommended — Dedicated `internal/supervisorforge` + `internal/supervisorflows` registered into `supervisorrun.Runner` + Hub gRPC relay:**
   - Preserves `NO MERGE BY DESIGN` on `internal/forge.Forge` (`internal/forge/forge.go:11`) so `internal/scheduler` can never accidentally gain merge authority.
   - Zero SSH needed for multi-host unblocking/post-deploy actions; reuses existing authenticated `HubService.Connect` stream (`proto/lotan/hub/v1/hub.proto:19`).
   - Each of the 6 flows is an isolated, testable Go state machine emitting typed `WakeException` payloads only when human/LLM judgment is required.
2. **Rejected — Adding `MergePR` to `internal/forge.Forge`:** Violates the foundational trust boundary between scheduler panes and merge authority (`internal/forge/forge.go:11-12`).
3. **Rejected — SSH fan-out from `lotan supervisor run` to remote hosts:** Brittle key/agent forwarding, fails across NAT, and duplicates the authenticated Hub relay already running on every `lotan loop`.

---

## 1. Supervisor Forge Boundary (`internal/supervisorforge`)

`internal/forge.Forge` (`internal/forge/forge.go:54`) and `internal/github.Client` remain **100% untouched** (`NO MERGE BY DESIGN`). A new package `internal/supervisorforge` wraps `gh` strictly for supervisor flows and is **forbidden from import by `internal/scheduler`** (enforced by a package-boundary test in `internal/supervisorforge`).

```go
package supervisorforge

type MergeMethod string // "squash" | "merge" | "rebase"

type PRSummary struct {
    Number           int
    HeadRef          string
    BaseRef          string
    HeadSHA          string
    Title            string
    Body             string
    Author           string
    Labels           []string
    Mergeable        string // "MERGEABLE" | "CONFLICTING" | "UNKNOWN"
    MergeStateStatus string // "CLEAN" | "BEHIND" | "BLOCKED" | "DIRTY" | ...
    Draft            bool
    URL              string
}

type ReleaseAsset struct {
    Name   string
    URL    string
    Digest string // sha256:... when provided
}

type ReleaseView struct {
    TagName    string
    Draft      bool
    Prerelease bool
    Assets     []ReleaseAsset
}

type Client interface {
    ListOpenPRs(ctx context.Context, repoRoot string, authors, labels []string) ([]PRSummary, error)
    PRFiles(ctx context.Context, repoRoot string, number int) ([]string, error)
    EditPRTitle(ctx context.Context, repoRoot string, number int, title string) error
    EditPRBody(ctx context.Context, repoRoot string, number int, body string) error
    MergePR(ctx context.Context, repoRoot string, number int, headSHA string, method MergeMethod, deleteBranch bool) error
    ClosePR(ctx context.Context, repoRoot string, number int, comment string) error
    ReopenPR(ctx context.Context, repoRoot string, number int) error
    ViewRelease(ctx context.Context, repoRoot string, tag string) (*ReleaseView, error)
    DownloadReleaseAsset(ctx context.Context, repoRoot string, tag, pattern, destDir string) error
}
```

- `MergePR` **always** passes `--match-head-commit <headSHA>` to `gh pr merge` (refusing empty `headSHA`) to prevent TOCTOU merges of unverified commits.
- `EditPRBody` passes `--body-file -` via stdin so Renovate rebase-checkbox updates never touch shell quoting.
- Honors `[forge] host` (`GH_HOST`) and local-only `[forge] token_env`, matching `internal/forge/github.go`, and scrubs secrets from error strings.
- Ships a deterministic `FakeClient` in `internal/supervisorforge/fake.go` for unit tests.

---

## 2. Hub gRPC Remote-Host Action Relay

### Protobuf (`proto/lotan/hub/v1/hub.proto`)

Additive fields on `Request.kind` (currently `1..12` at `hub.proto:112-135`) and `Reply.result` (currently `2..13` at `hub.proto:212-237`), following existing wire rules (no 64-bit ints, RFC 3339 UTC strings):

```protobuf
// In message Request.oneof kind:
ClearExhausted clear_exhausted = 13;
DrainAdd       drain_add       = 14;
KillPane       kill_pane       = 15;

// In message Reply.oneof result:
ClearExhaustedResult clear_exhausted = 14;
DrainAddResult       drain_add       = 15;
KillPaneResult       kill_pane       = 16;

message ClearExhausted {
  string run_id = 1; // required; validated by config.ValidRunID
  string reason = 2; // bounded <= 256 bytes, audit-logged
}
message ClearExhaustedResult {
  bool cleared = 1;
}

message DrainAdd {
  string bead_id = 1; // required; validated by beadIDPattern
  string reason  = 2; // bounded <= 256 bytes
}
message DrainAddResult {
  bool admitted = 1;
}

message KillPane {
  string run_id  = 1; // required; validated by config.ValidRunID
  string pane_id = 2; // optional; empty targets the run's active worker pane
  string reason  = 3; // bounded <= 256 bytes
}
message KillPaneResult {
  bool killed = 1;
}
```

### Hub Server HTTP Relay Routes (`internal/hubserver/http.go`, `api.go`, `relay.go`)

All behind `requireAuth` (session cookie or bearer token), matching existing `POST /api/v1/clients/{clientId}/answers` (`http.go:223`):
- `POST /api/v1/clients/{clientId}/clear-exhausted` → relays `ClearExhausted` → `200 ClearExhaustedResult`
- `POST /api/v1/clients/{clientId}/drain-add` → relays `DrainAdd` → `200 DrainAddResult`
- `POST /api/v1/clients/{clientId}/kill-pane` → relays `KillPane` → `200 KillPaneResult`

### Client-Side Action Guardrails (`internal/hubclient/actions.go`, `dispatch.go`)

- **`ClearExhausted`:** Validates `config.ValidRunID`, locks `a.mu`, checks board state (returns `ERROR_CODE_REFUSED` if run is not exhausted/parked), and calls the store/journal exhaustion-clear helper with actor `supervisor`.
- **`DrainAdd`:** Validates `beadIDPattern`, re-checks fresh `a.Beads.Show(bead)` on the target host, refuses (`ERROR_CODE_REFUSED`) if the bead carries `needs-spec`, `needs-human`, or matches `never_unattended` guardrails, then adds to `drains`.
- **`KillPane`:** Validates `config.ValidRunID`, verifies the pane belongs to that active run via `hubclient`'s `HC` (`*hcrpc.Client`, returning `ERROR_CODE_UNAVAILABLE` when `HC` is nil on non-`herdr-core` hosts; never killing arbitrary panes), and terminates it cleanly.

---

## 3. Flow Registry & Structured LLM Wake Exception Payload

`internal/supervisorflows` defines a uniform `Flow` interface registered into `internal/supervisorrun.Runner`:

```go
package supervisorflows

type WakeSeverity string // "actionable" | "escalate" | "approval"

type WakeException struct {
    Schema      string         `json:"schema"` // "lotan.supervisor.wake/v1"
    Flow        string         `json:"flow"`   // "closeout"|"renovate"|"unblock"|"self_release"|"alerts"|"deploy"
    Kind        string         `json:"kind"`   // e.g. "rebase-conflict", "ci-red", "delta-spec-unsynced", "release-failed", "new-alert", "deploy-exec", "non-transient-exhaustion"
    Severity    WakeSeverity   `json:"severity"`
    Repo        string         `json:"repo,omitempty"`
    Target      string         `json:"target,omitempty"` // PR#, bead ID, run ID, tag, or channel/fingerprint
    Summary     string         `json:"summary"`          // control-scrubbed, <= 512 bytes
    Facts       map[string]any `json:"facts,omitempty"`  // structured non-secret context
    DedupKey    string         `json:"dedup_key"`        // suppresses repeat wakes while unchanged
    CreatedAt   string         `json:"created_at"`       // RFC 3339 UTC
}

type Flow interface {
    Name() string
    Enabled(cfg config.Supervisor) bool
    Interval(cfg config.Supervisor) time.Duration // 0 for event/explicit-only flows
    Tick(ctx context.Context, env Env) ([]WakeException, error)
}
```

- **Zero-token happy path:** When `Tick` returns `nil, nil`, `supervisorrun.Runner` records flow metrics in `runtime-state.json` and **does not** prompt the LLM.
- **Bounded wake:** When `Tick` emits a `WakeException` whose `DedupKey` has not been woken since the state changed, `Runner` formats the scrubbed JSON envelope into a single bounded prompt turn for the supervisor LLM.
- **Untrusted text:** Any external string (PR title, alert message, CI check name) is passed through `term.ScrubTerminalText`, length-capped, and wrapped in `<untrusted-flow-data>` delimiters before reaching a wake prompt.

---

## 4. Local-Only `[supervisor.unblock]` Configuration (`internal/config`)

Added to `config.Supervisor` (`internal/config/supervisor.go`) and `BuiltinSupervisorPlugins()` (`internal/config/supervisor_plugins.go`), strictly local-only (excluded from `committableKeys`, refused before decode in committed `.agents/lotan.toml` with exit `2`):

```go
type SupervisorUnblock struct {
    Enabled              bool       `toml:"enabled"`                // default false
    PollIntervalSeconds  int        `toml:"poll_interval_seconds"`  // 60..3600, default 300
    MaxAutoClearsPerRun  int        `toml:"max_auto_clears_per_run"`// 1..5, default 2
    StallMinutes         int        `toml:"stall_minutes"`          // 5..120, default 15
    MaxBranchResets      int        `toml:"max_branch_resets"`      // 0..3, default 1
    AutoAdmitBlockers    bool       `toml:"auto_admit_blockers"`    // default true
    TransientPatterns    StringList `toml:"transient_patterns"`     // default ["429", "rate limit", "rate-limit", "timeout", "temporary failure in name resolution", "no such host", "502", "503", "504", "already merged"]
}
```

---

## 5. The Six Deterministic Flow State Machines (`internal/supervisorflows`)

### Flow #1: Epic Closeout (`closeout.go`)
- **Config:** `[supervisor.closeout]` (`enabled`, `max_rebase_rounds`, `max_fix_rounds`, `auto_close_research_epics`, `release_please_wait_minutes`).
- **Go happy path:**
  1. Single-flight per `(repo, epic)` over drained epics in `pr-open`, `awaiting-release-pr`, `release-failed`, or completed research epics without an `epic/<id>` branch (`auto_close_research_epics = true`).
  2. For finished research epics with no open PR/branch: archives active `openspec/changes/<name>/` via `openspec_archive.py` on a clean PR if still active on `origin/main` (escalating `delta-spec-unsynced`), else closes the epic bead via `bd close` directly in Go.
  3. For `epic/<id>` PRs: runs `openspec_archive.py archive --repo <tmp> --change <name> --epic <epic>` in a detached worktree when active (`delta-spec-unsynced` → emit wake); verifies Conventional Commit PR title (`EditPRTitle`); runs clean `git fetch && git rebase origin/main` + `--force-with-lease` capped at `max_rebase_rounds` (conflict → abort rebase & emit `rebase-conflict` wake); honors `terminal_gate` (`ready-pr` / CI poll on `headRefOid` / red CI past `max_fix_rounds` → emit `ci-red` wake); on green CI + `CLEAN`, calls `supervisorforge.MergePR` with `--match-head-commit`.
  4. After merge (`release.mode == "release-please"`): waits up to `release_please_wait_minutes` for a Release Please PR, performs one `ClosePR`+`ReopenPR` nudge if no CI starts within 60s (`GITHUB_TOKEN` pushes), and merges with `--match-head-commit` when `release_pr_merge == "auto"` (or creates a `pending_approvals` card when `"human"`).
- **LLM wake edges:** `rebase-conflict`, `ci-red`, `delta-spec-unsynced`, `release-failed`.

### Flow #2: Renovate PRs (`renovate.go`)
- **Config:** `[supervisor.renovate]` (`enabled`, `poll_interval_minutes`, `auto_merge_majors`, `merge_method`, `max_fix_attempts`, `authors`, `labels`).
- **Go happy path:**
  1. Lists open PRs matching `authors` (and `labels` when non-empty) via `supervisorforge.ListOpenPRs`, skipping drafts and `needs-human`, pruning closed/merged PRs from `~/.lotan/supervisor/renovate-state.json`.
  2. Fail-safe major classification (title `!:`, `(major)`, `update major`, major labels, semver bump table, ambiguous grouped PRs) and `PRFiles` guardrail check against `never_unattended` (notifies once per `headSHA`, never auto-merges or auto-drains).
  3. If `CONFLICTING` or `BEHIND`: toggles `- [ ] <!-- rebase-check -->` → `- [x] <!-- rebase-check -->` via `supervisorforge.EditPRBody` once per `headSHA`.
  4. If green + `CLEAN`: merges minor/patch (or majors when `auto_merge_majors = true`) via `supervisorforge.MergePR` (`--match-head-commit`, configured `merge_method`); notifies once per `headSHA` for green majors when `auto_merge_majors = false`.
  5. If CI red: deduplicates open `renovate-fix` beads, files + admits one-bead drain up to `max_fix_attempts`, then labels `needs-human` and wakes LLM (`renovate-fix-exhausted`).
- **LLM wake edges:** `renovate-major-approval` (once per SHA), `renovate-guardrail`, `renovate-fix-exhausted`.

### Flow #3: Mechanical Unblocking (`unblock.go`)
- **Config:** `[supervisor.unblock]` (default `enabled = false`).
- **Go happy path (local or via Hub gRPC relay):**
  1. **Transient exhaustions:** Inspects exhausted runs across Hub/local clients. If the exhaustion reason matches `transient_patterns` (or the associated PR is already merged) AND `runtime-state.json` `reset_counters["clear:"+repo+":"+run] < max_auto_clears_per_run`, invokes `ClearExhausted` and increments the counter. Otherwise emits `non-transient-exhaustion` wake.
  2. **Upstream blockers:** For blocked drained beads whose upstream blocker is open and lacks `needs-spec`, `needs-human`, and `never_unattended` guardrails, invokes `DrainAdd` when `auto_admit_blockers = true`.
  3. **Stalled panes:** Tracks per-pane SHA-256 screen digest + `first_seen_unchanged_at` in `runtime-state.json`. If unchanged for `>= stall_minutes` (default 15m) with no pending human question, invokes `KillPane` so the scheduler respawns cleanly.
  4. **Wedged branch reset:** When a clean branch reset is needed and `reset_counters["branch:"+repo+":"+branch] < max_branch_resets` (default 1), performs one bounded reset; on repeat, emits `branch-reset-exhausted` wake.
- **LLM wake edges:** `non-transient-exhaustion`, `branch-reset-exhausted`, `unblock-relay-unsupported`.

### Flow #4: Self-Release (`self_release.go`)
- **Config:** `[supervisor.self_release]` (`enabled`, `source_repo`, `tag_prefix` default `"v"`, `require_approval`).
- **Trigger:** **Explicit trigger only** (`Interval()` returns `0`). Invoked via `lotan supervisor self-release run [--json]`, Hub `POST /api/v1/supervisors/{id}/control` (`action: "self_release"`), or the supervisor LLM calling `lotan supervisor self-release run` when a merged `main` fix unblocks a drain.
- **Go happy path:**
  1. Verifies `source_repo` contains `cmd/lotan`, fetches `origin/main`, and checks `RELEASE_HOLD` is absent at target SHA (if present → fail closed with `release-hold-active`).
  2. If `require_approval = true` and no approval recorded, creates a `pending_approvals` card (`kind: "self_release"`) and pauses until approved.
  3. Computes next patch tag (`<tag_prefix>X.Y.Z`), creates annotated tag + pushes, polls `release.yml` workflow run for that SHA until success (failure → emit `release-failed` wake).
  4. Downloads release tarball + `checksums.txt` via `supervisorforge.ViewRelease`/`DownloadReleaseAsset`, verifies SHA-256 before atomic binary swap, runs `lotan init --user --yes` and `lotan verify`.
  5. Verifies every local conductor PID re-execs to the new version by checking `/proc/<pid>/exe --version` (on Linux; `ps`/heartbeat version check fallback on Darwin) within bounded timeout, then clears waiting runs via `ClearExhausted`.
- **LLM wake edges:** `release-failed`, `reexec-timeout`.

### Flow #5: Alert Watch & Generic HTTP/JSON Feed (`alerts.go`, `alerts_feed.go`)
- **Config:** `[supervisor.alerts]` (existing schema in `internal/config/supervisor.go:61-90`, already supporting `transport = "http" | "command" | "mcp"`, `endpoint`, `credential_env`, `command`, `channel_patterns`, `exclude_channels`, `target_repo`, `channel_repos`, `drain_mode`, `max_drain_priority`, `parent_epic`).
- **Generic HTTP/JSON Feed Contract (`schema: "lotan.supervisor.alerts.feed/v1"`):**
  - **Request:** `GET <endpoint>?since=<rfc3339-or-cursor>&limit=<n>`
    - Optional header `Authorization: Bearer $<credential_env>` when `credential_env` is configured (value read from process env at poll time, never logged or persisted).
    - `Accept: application/json`, 15s HTTP timeout, 4 MiB response body cap.
  - **Response (`200 OK`, `application/json`):**
    ```json
    {
      "schema": "lotan.supervisor.alerts.feed/v1",
      "cursor": "opaque-next-cursor-or-rfc3339",
      "channels": [
        { "id": "ch-1", "name": "alerts-prod" }
      ],
      "messages": [
        {
          "id": "msg-991",
          "channel_id": "ch-1",
          "channel_name": "alerts-prod",
          "timestamp": "2026-12-16T21:00:00Z",
          "fingerprint": "optional-stable-alert-key",
          "severity": "critical",
          "state": "firing",
          "title": "PostgreSQL replication lag > 30s",
          "body": "instance=pg-02 lag=45s",
          "url": "https://alerts.example/991"
        }
      ]
    }
    ```
  - **`command` transport:** Executes configured `Command` argv (no shell) with `LOTAN_ALERTS_SINCE=<cursor>` env var and parses the exact same `lotan.supervisor.alerts.feed/v1` JSON from stdout (capped at 4 MiB).
  - **`mcp` transport (legacy fallback):** Go does not speak MCP directly; when an enabled source uses `transport = "mcp"`, Go enforces `poll_interval_seconds` and emits a scheduled `alerts-mcp-poll` wake so the supervisor LLM runs `lotan-supervisor-alerts.md` on cadence.
- **Go happy path (`http` and `command`):**
  1. Loads watermarks from `~/.lotan/supervisor/alerts-state.json` (`0600`, flock, atomic `fspath.WriteFileAt`).
  2. Polls feed, filters channels by `channel_patterns` / `exclude_channels` (`path.Match`), maps target repo via `channel_repos` → `target_repo`.
  3. Computes stable dedup fingerprint (`msg.Fingerprint` if set, else normalized `source + channel + title`).
  4. Checks open beads in target repo (`bd list --label source:<name>`):
     - **Known firing alert (open bead exists):** appends occurrence comment in Go (rate-limited) — **0 LLM tokens**.
     - **Resolved alert (`state == "resolved"`, open bead exists):** appends resolution comment in Go — **0 LLM tokens**.
     - **Brand-new unrecognized firing alert:** enforces `never_unattended` / `max_drain_priority` / `drain_mode` (`auto` | `ask` | `bead-only`) guardrails and emits one-shot `new-alert` `WakeException` (wrapped in `<untrusted-flow-data>`) for LLM diagnosis & bead creation.
  5. Advances watermark only after processing succeeds.

### Flow #6: Deploy Plumbing (`deploy.go`)
- **Config:** `[supervisor.deploy]` (`enabled`, `require_approval`, `persona`).
- **Go happy path:**
  1. Scans managed repos/clients for unblocked deploy beads or pending `lotan ask` deploy approvals.
  2. Evaluates `never_unattended` guardrails first (strictly enforced — **never** bypassed even when `require_approval = false`).
  3. Runs `blast_radius.py` (when present in the target repo) with bounded timeout to build a structured summary; surfaces a `pending_approvals` card (`kind: "deploy"`, `summary`, `details: blastRadiusSummary`) into `runtime-state.json` (which flows immediately to Hub UI and `lotan supervisor attach`).
  4. If `require_approval == false` AND no `never_unattended` guardrail triggers, auto-approves the card in Go and records the audit trail; otherwise waits for operator Approve/Reject from Hub UI or TUI.
  5. On approval: wakes the supervisor LLM with `deploy-exec` exception (carrying the approved card ID, repo, persona, and blast-radius summary) to dispatch the `lotan-deploy` subagent.
  6. Post-deploy: once the deploy subagent finishes, Go verifies the deploy bead is closed (or flags `deploy-bead-unclosed`) and clears dependent exhausted/blocked runs via `ClearExhausted` (local or Hub gRPC relay).

---

## 6. Security, Failure Modes & Load-Bearing Assumptions

| Failure mode | Mitigation |
|---|---|
| `internal/scheduler` accidentally imports `internal/supervisorforge` | Architecture test fails CI if `internal/scheduler` depends on `internal/supervisorforge` directly or transitively. |
| Race condition on PR merge after CI check | `supervisorforge.MergePR` strictly requires non-empty `headSHA` and passes `--match-head-commit`. |
| Remote host runs older `lotan loop` lacking `ClearExhausted`/`DrainAdd`/`KillPane` | Client returns `ERROR_CODE_UNSUPPORTED`; Hub maps to `501`/`409`, supervisor logs once and falls back to LLM wake. |
| Malicious/untrusted text in PR title or HTTP alert feed | Control-scrubbed via `term.ScrubTerminalText`, size-capped, wrapped in `<untrusted-flow-data>`, never interpolated into shell commands. |
| Alert feed credential leakage | `credential_env` names an env var only; token is injected into HTTP `Authorization` header at request time and never logged or written to `alerts-state.json` or `runtime-state.json`. |
| Auto-clear / branch-reset infinite loop | Hard per-run/per-branch counters persisted in `runtime-state.json` (`max_auto_clears_per_run`, `max_branch_resets`). |
| `require_approval = false` vs `never_unattended` | `never_unattended` check runs *before* `require_approval` and unconditionally forces human approval. |

**Load-bearing assumptions:**
1. `supervisor-runtime` provides `internal/supervisorrun.Runner` with `runtime-state.json` (`pending_approvals`, `reset_counters`), `Hub` control dispatch, and a hook to register periodic/explicit flows and enqueue bounded LLM wakes.
2. `supervisor-plugins` provides `config.Supervisor` with `closeout`, `deploy`, `self_release`, `renovate`, `alerts` tables and `BuiltinSupervisorPlugins()` so `[supervisor.unblock]` slots in cleanly as the 8th built-in plugin.
3. Every target repository's `gh` CLI supports `gh pr merge --match-head-commit`.

---

## 7. Behavior-Driven Testing Strategy (`docs/testing.md`)

Strictly behavioral through public interfaces; zero prose assertions or private-internal tests:
- **`internal/config`:** `[supervisor.unblock]` defaults (`enabled = false`), validation bounds, committed-layer refusal, and `BuiltinSupervisorPlugins()` registration.
- **`internal/supervisorforge`:** `gh` argv construction (`--match-head-commit` mandatory, empty `headSHA` refused, `EditPRBody` via stdin, `GH_HOST` / `token_env` routing, secret scrubbing) using fake `gh` stub + package-import guard proving `internal/scheduler` does not import `internal/supervisorforge`.
- **`internal/hubclient` & `internal/hubserver`:** End-to-end gRPC + HTTP relay tests for `ClearExhausted`, `DrainAdd` (including `needs-spec`/`needs-human`/`never_unattended` refusal), and `KillPane` (including auth enforcement and `ERROR_CODE_UNSUPPORTED` handling).
- **`internal/supervisorflows`:** Table-driven state-machine tests per flow using `supervisorforge.FakeClient`, fake Hub/local action stubs, and `httptest.Server` for `lotan.supervisor.alerts.feed/v1` — verifying 0 LLM wakes on happy paths, exact `WakeException` emission on each bounded failure edge, safety caps (`max_auto_clears_per_run`, `max_branch_resets`, `stall_minutes`), `RELEASE_HOLD` fail-closed, SHA-256 checksum verification before install, and `never_unattended` overriding `require_approval = false`.
- **`internal/cli` & `internal/hubui/web`:** CLI tests for `lotan supervisor unblock [--json]` and `lotan supervisor self-release run [--json]` + Vitest tests for deploy blast-radius cards and self-release control action.
