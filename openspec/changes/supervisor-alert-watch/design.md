# Design: Supervisor Alert Watch (`supervisor-alert-watch`)

## Architecture Overview

The change connects four clean layers without introducing new Go dependencies or breaking existing wire contracts:

1. **Local-only Configuration (`internal/config`):** Adds `[supervisor.alerts]` and `[supervisor.alerts.sources.<name>]` to `config.Config`, excluded from `committableKeys` (`internal/config/enterprise.go:169`), decoded with per-source map merging across layers (`~/.lotan/config.toml` → `~/.lotan/repos/<key>/config.toml` → `$LOTAN_CONFIG` → `--config`), and readable standalone via `config.LoadSupervisorAlerts(home)` for invocations outside any repository.
2. **CLI & Local Supervisor State (`internal/cli`, `internal/supervisor`):** Adds `lotan supervisor alerts [--json]` (`lotan.supervisor.alerts/v1`), exposes `supervisor` in `lotan config` JSON, and records same-host live supervisors in `~/.lotan/supervisor/registry.json` (`0600`) during `lotan supervisor heartbeat [--offline]` so hub-less and hub-backed hosts share one discovery model.
3. **Optional Hidden Skill & Provider References (`.lotan/skills/`):** Ships `.lotan/skills/lotan-supervisor-alerts.md` (`disable-model-invocation: true`, 0 passive bytes) and `.lotan/skills/lotan-supervisor-alerts/references/discord-mcp.md`. `.lotan/skills/lotan-supervisor.md` gates loading on `lotan supervisor alerts --json` (`enabled && active`) and handles soft in-place refreshes.
4. **Leader-to-Supervisor Skill Update Propagation (`internal/prompts`, `internal/scheduler`, `internal/conductor`, `internal/hubclient`, `internal/supervisor`, `proto/lotan/hub/v1/hub.proto`):** Computes `prompts.Prompts.SupervisorSkill` independently of `Prompts.Supervisor`, persists per-repo baseline across reload re-execs (`<stateDir>/supervisor-skill-fingerprint`), publishes the digest on `TickReportDocument.prompts_supervisor_skill` and additive Hub `RepoState.supervisor_skill_fingerprint`, and sends a cross-conductor-deduped (`~/.lotan/supervisor/skill-briefs.json`) non-fatal `WriteChars` notice to live same-host supervisor panes.

---

## 1. Go Configuration Schema, Layering, Validation & Redaction

### Types (`internal/config/supervisor.go`, wired in `internal/config/types.go`)

```go
type Supervisor struct {
	Alerts SupervisorAlerts `toml:"alerts"`
}

type SupervisorAlerts struct {
	Enabled             bool                   `toml:"enabled"`
	PollIntervalSeconds int                    `toml:"poll_interval_seconds"`
	LookbackHours       int                    `toml:"lookback_hours"`
	DrainMode           string                 `toml:"drain_mode"`
	MaxDrainPriority    *int                   `toml:"max_drain_priority"`
	Sources             map[string]AlertSource `toml:"sources"`
}

type AlertSource struct {
	Enabled          bool              `toml:"enabled"`
	Provider         string            `toml:"provider"`
	Transport        string            `toml:"transport"`
	Server           string            `toml:"server"`
	Command          StringList        `toml:"command"`
	Endpoint         string            `toml:"endpoint"`
	CredentialEnv    string            `toml:"credential_env"`
	ChannelPatterns  StringList        `toml:"channel_patterns"`
	ExcludeChannels  StringList        `toml:"exclude_channels"`
	TargetRepo       string            `toml:"target_repo"`
	ChannelRepos     map[string]string `toml:"channel_repos"`
	DrainMode        string            `toml:"drain_mode"`
	MaxDrainPriority *int              `toml:"max_drain_priority"`
	ParentEpic       string            `toml:"parent_epic"`
}
```

### Defaults (`DefaultSupervisor`, `DefaultSupervisorAlerts`, `DefaultAlertSource`)

- `SupervisorAlerts`: `Enabled: false`, `PollIntervalSeconds: 600`, `LookbackHours: 24`, `DrainMode: "auto"`, `MaxDrainPriority: nil`, `Sources: map[string]AlertSource{}`.
- `AlertSource` (applied when a source `<name>` is first created in a layer): `Enabled: true`, `Command: []string{}`, `ChannelPatterns: []string{}`, `ExcludeChannels: []string{}`, `ChannelRepos: map[string]string{}` (empty strings/nil pointers for overrides so unset fields inherit top-level defaults).
- `Config.Supervisor` is initialized to `DefaultSupervisor()` in `DefaultConfig(repoRoot)` (`internal/config/types.go:1219`).

### Trust Boundary, Unknown-Key Walking & Layered Map Merge

- **Local-only enforcement (`internal/config/enterprise.go`):** `supervisor` is omitted from `committableKeys`. `refuseCommittedNonAllowlisted` (`internal/config/enterprise.go:225`) refuses any key under `[supervisor]`, `[supervisor.alerts]`, or `[supervisor.alerts.sources.*]` in a committed layer (`.agents/lotan.toml` or any alias held to committed-layer rules) before decode, naming the key and local layer and never echoing values.
- **Exact unknown-key checking beneath `map[string]Struct` (`internal/config/decode.go:253`):** Update `knownBelow(t reflect.Type, rest []string)` so when `t.Kind() == reflect.Map`, it consumes the map-key segment and advances `t = t.Elem()` instead of returning `true` immediately. For `map[string]string` (`worker.env`, `channel_repos`), `t.Elem()` is `string` (still accepts any key and stops on next segment); for `map[string]AlertSource`, subsequent segments validate strictly against `AlertSource`'s `toml` tags so typos like `supervisor.alerts.sources.homelab.servr` are refused as `unknown key`.
- **Per-source map-level merge (`decodeSupervisor` in `internal/config/decode.go`):** Wired in `layerDestinations` (`{"supervisor", &cfg.Supervisor}`) and dispatched in `decodeLayer`'s switch (mirroring `decodeSelection`). Rather than letting BurntSushi overwrite an entire `map[string]AlertSource` entry with a zeroed struct on higher layers:
  1. Decode `[supervisor]` → `[supervisor.alerts]` scalar keys directly into `cfg.Supervisor.Alerts` (preserving earlier layers' untouched fields).
  2. For each `[supervisor.alerts.sources.<name>]` primitive: fetch existing `src, ok := cfg.Supervisor.Alerts.Sources[name]` (or `DefaultAlertSource()` if `!ok`), preserve its `ChannelRepos` map, decode the layer's fields into `&src` (merging `channel_repos` key-by-key so a per-repo layer can add/override one channel route without dropping others), and store `src` back into `cfg.Supervisor.Alerts.Sources[name]`.
  3. Result: `~/.lotan/repos/<key>/config.toml` can disable a user-global source with only `[supervisor.alerts.sources.homelab-discord]\nenabled = false`, override `target_repo` or `parent_epic`, or add an additional source without repeating global fields.

### Validation Rules (`validateSupervisor` in `internal/config/supervisor.go`, called in `validateEnterprise`)

Every refusal names the offending dotted key and never echoes secrets/URLs:
- `supervisor.alerts.poll_interval_seconds`: integer `60..86400`.
- `supervisor.alerts.lookback_hours`: integer `1..168`.
- `supervisor.alerts.drain_mode`: one of `"auto"`, `"ask"`, `"bead-only"`.
- `supervisor.alerts.max_drain_priority`: when non-nil, integer `0..4`.
- For each source `<name>` (iterated in sorted order for deterministic errors):
  - `<name>` matches `^[a-z0-9][a-z0-9._-]{0,63}$` (safe for `source:<name>` bead labels and JSON keys).
  - `provider`: one of `"discord"`, `"datadog"`, `"slack"`, `"custom"`.
  - `transport`: one of `"mcp"`, `"command"`, `"http"`.
  - Transport-specific requirements:
    - `transport == "mcp"`: `server` required, non-empty, no whitespace or control characters; `command` and `endpoint` must be empty.
    - `transport == "command"`: `command` required non-empty, each element non-empty with no control characters; `server` and `endpoint` must be empty.
    - `transport == "http"`: `endpoint` required and must satisfy `isOTLPEndpointURL` (`https://` or loopback `http://`, host required, no userinfo, no control characters; error never echoes value); `server` and `command` must be empty.
  - `credential_env`: when non-empty, matches `envNamePattern` (`^[A-Za-z_][A-Za-z0-9_]*$`).
  - `channel_patterns`: required non-empty when `provider` is `"discord"` or `"slack"`; every pattern non-empty, no control characters, and valid under `path.Match(p, "")` (`!errors.Is(err, path.ErrBadPattern)`).
  - `exclude_channels`: every entry non-empty, no control characters, valid `path.Match` glob.
  - `target_repo`: when non-empty, no control characters, expandable via `fspath.ExpandUser` (refuses `~otheruser`).
  - `channel_repos`: every key non-empty, no control characters, valid `path.Match` glob; every value non-empty, no control characters, expandable via `fspath.ExpandUser`.
  - `drain_mode`: when non-empty, one of `"auto"`, `"ask"`, `"bead-only"`.
  - `max_drain_priority`: when non-nil, `0..4`.
  - `parent_epic`: when non-empty, matches `^[A-Za-z0-9._:-]+$`.

### Standalone Loader & Private State Paths (`internal/config/supervisor.go`)

- `LoadSupervisorAlerts(home string) (SupervisorAlerts, error)`: mirrors `LoadServer(home)` (`internal/config/server.go:68`) — reads `ServerConfigPath(home)` (`~/.lotan/config.toml`) via `readUserGlobalLayer` (0600, regular, owner-owned, single-link, no symlink), decodes `[supervisor]` via `decodeSupervisor`, refuses unknown keys under `supervisor`, and runs `validateSupervisor`. Missing file or absent `[supervisor]` returns `DefaultSupervisorAlerts(), nil`.
- Path helpers (pure, read-only, rooted under `fspath.PrivateRootUnder(home)`):
  - `SupervisorDir(home string) string` → `<home>/.lotan/supervisor`
  - `SupervisorAlertsStatePath(home string) string` → `<home>/.lotan/supervisor/alerts-state.json`
  - `SupervisorRegistryPath(home string) string` → `<home>/.lotan/supervisor/registry.json`
  - `SupervisorBriefStatePath(home string) string` → `<home>/.lotan/supervisor/skill-briefs.json`

### Redaction & `lotan config` JSON (`internal/cli/config_cmd.go`)

- Add `Supervisor configSupervisorDocument` (`json:"supervisor"`) to `configDocument` directly after `Notifications` (before `Registrations`).
- `configSupervisorAlertsDocument` mirrors `SupervisorAlerts` with deterministic non-nil empty slices/maps (`[]`/`{}`, never `null`). `sources` maps `<name>` → `configAlertSourceDocument` (Go's `encoding/json` sorts map keys deterministically).
- No literal secrets exist in the schema (`credential_env` names an env var; `endpoint` forbids userinfo). Validation errors for `endpoint` never echo the URL.
- All four `TestConfigGolden` fixtures under `internal/cli/testdata/golden/TestConfigGolden/` are updated to include the default `"supervisor"` block (`enabled: false`, `sources: {}`).

---

## 2. CLI Contracts (`internal/cli/supervisor_cmd.go`)

### `lotan supervisor` Verb Dispatch

Extend `runSupervisorSubcommand` (`internal/cli/supervisor_cmd.go:31`) to accept `heartbeat` and `alerts` (plus `-h`/`--help`). Update usage in `supervisorUsage` and `internal/cli/argv.go:226`.

### `lotan supervisor alerts [--json]`

- Accepts both global `lotan --json supervisor alerts` and subcommand `lotan supervisor alerts --json` (same pattern as `runDrainStatus` in `internal/cli/drain_status_cmd.go:13`), plus global `--repo`, `--config`, `--state-dir`. Read-only: creates no directories or files.
- **Scope resolution:**
  - If `--repo`, `$LOTAN_REPO`, `--config`, or `$LOTAN_CONFIG` is set, OR `runGit` (`git rev-parse --show-toplevel`, reusing `internal/cli`'s `stubGit` test seam) succeeds from cwd: load full layered config via `resolveConfig(opts)`, set `scope = "repo"`, `repo_root = cfg.RepoRoot`. For each source, resolve `effective.target_repo`: expand `source.TargetRepo` via `fspath.ExpandUser` when non-empty, else inherit `cfg.RepoRoot`.
  - Otherwise (no repo flag/env and cwd outside git): load user-global config via `config.LoadSupervisorAlerts(home)`, set `scope = "user"`, `repo_root = ""`. Expand `source.TargetRepo` when set (leave `""` if unset).
  - Always resolve per-source effective `drain_mode` (source override if non-empty else top-level `drain_mode`), `max_drain_priority` (source override if non-nil else top-level `max_drain_priority`), and expanded `channel_repos` paths.
- **JSON contract (`schema: "lotan.supervisor.alerts/v1"`):**
  ```json
  {
    "schema": "lotan.supervisor.alerts/v1",
    "scope": "repo",
    "repo_root": "/abs/path/to/repo",
    "enabled": true,
    "active": true,
    "state_file": "/abs/home/.lotan/supervisor/alerts-state.json",
    "poll_interval_seconds": 600,
    "lookback_hours": 24,
    "drain_mode": "auto",
    "max_drain_priority": null,
    "sources": [
      {
        "name": "homelab-discord",
        "enabled": true,
        "provider": "discord",
        "transport": "mcp",
        "server": "zaphon",
        "command": [],
        "endpoint": "",
        "credential_env": "",
        "channel_patterns": ["alerts", "alerts-*"],
        "exclude_channels": ["lotan-alerts"],
        "target_repo": "/abs/path/to/homelab",
        "channel_repos": {},
        "drain_mode": "auto",
        "max_drain_priority": null,
        "parent_epic": ""
      }
    ]
  }
  ```
  - `active` is `enabled && atLeastOneEnabledSource`.
  - `sources` is sorted byte-wise by `name`, rendered as `[]` when empty (never `null`).
- **Text output (without `--json`):**
  - When `!active`: `alerts: disabled` (or `alerts: enabled (no active sources)` when `enabled = true` and 0 enabled sources), followed by `state: <state_file>`.
  - When `active`: summary line (`alerts: enabled (<N> active source(s), poll <S>s, lookback <H>h, drain <mode>)`), one compact line per source (`- <name> [<provider>/<transport>]: <enabled|disabled> target=<repo> patterns=<globs>`), and `state: <state_file>`.
- **Exit codes:** `0` on success, `2` (`exitError`/`exitUsage`) on bad flags or invalid/refused config.

### `lotan supervisor heartbeat [--offline]` Local Registry Sync

In `runSupervisorHeartbeat` (`internal/cli/supervisor_cmd.go:52`), before the `if !server.Enabled { return exitOK }` early return:
- Resolve `host`, `terminalID` (flag `--terminal` → `$HC_TERMINAL_ID` → `$HERDR_PANE_ID` → `$ZELLIJ_PANE_ID` → `$TMUX_PANE`), detected `mux_backend` (`"herdr-core" | "herdr" | "zellij" | "tmux" | ""`), `session` (`$ZELLIJ_SESSION_NAME` when on zellij), `machine` (default `"local"`), and `id` (`host:terminalID` or `host`).
- Update `~/.lotan/supervisor/registry.json` via `internal/supervisor.UpsertRegistry` (or `RemoveRegistry` on `--offline`), best-effort with a stderr warning if the private path is unsafe — ensuring hub-less hosts (`[server] enabled = false`) still register their live supervisor pane for direct skill-update briefs, while hub-enabled hosts continue posting to `POST /api/v1/supervisors/heartbeat` / `DELETE /api/v1/supervisors/{id}` unchanged.
- **Herdr-core opt-in label (`lotan.supervisor`):** Because `herdrcore.CLI.WriteChars` refuses unlabelled foreign terminals (`internal/herdrcore/client.go:358`), when `mux_backend == "herdr-core"` and `terminalID != ""`, `runSupervisorHeartbeat` best-effort stamps `lotan.supervisor=<id>` on `terminalID` via `herdrcore.CLI.SetSupervisorLabel` (and clears `lotan.supervisor=` on `--offline`). This opts only the registered supervisor pane into direct briefs while keeping unlabelled user terminals refused.

---

## 3. Watermark State File Schema (`~/.lotan/supervisor/alerts-state.json`)

Owned by the supervisor alert-watch skill (never committed to any repo):

```json
{
  "schema_version": 1,
  "updated_at": "2026-12-16T04:30:00Z",
  "sources": {
    "<source-name>": {
      "channels": {
        "<channel-id>": {
          "name": "alerts",
          "last_message_id": "1582600000000000001",
          "last_seen_at": "2026-12-16T04:29:50Z",
          "last_polled_at": "2026-12-16T04:30:00Z"
        }
      }
    }
  }
}
```

- **Permissions & atomicity:** Directory `~/.lotan/supervisor/` mode `0700`; file mode `0600`; written via temp file + `mv` in the same directory so a crash mid-write never truncates watermarks.
- **Cold start & corruption:** Absent file starts from `now - lookback_hours`. Corrupt/unparseable JSON is moved aside to `alerts-state.json.corrupt-<utc-ts>`, warned once to the human, and re-initialized with `lookback_hours` (relying on open `alert`-labeled bead checks to prevent duplicate filings).

---

## 4. Leader-to-Supervisor Skill Update Detection & Soft In-Place Refresh

### 4.1 Fingerprinting (`internal/prompts/prompts.go`)

Extend `prompts.Prompts` with:
- `SupervisorSkill string` — 64-hex SHA-256 over the supervisor skill surface, or `""` if no supervisor skill files exist.
- `SupervisorSkillPaths []string` — sorted actual file paths hashed.
- `(p Prompts) SupervisorSkillChangedFrom(recorded string) bool`: returns `p.SupervisorSkill != "" && recorded != "" && p.SupervisorSkill != recorded` (identical baseline-first invariant to `SupervisorChangedFrom`).

Files hashed by `resolveSupervisorSkill(cfg, coreRoot)` in deterministic byte-sorted order:
1. Core files under `coreRoot` (checkout in committed mode, `~/.lotan/user-assets` in stealth mode):
   - `<coreRoot>/.lotan/skills/lotan-supervisor.md`
   - `<coreRoot>/.lotan/skills/lotan-supervisor-alerts.md`
   - Immediate regular `.md` files under `<coreRoot>/.lotan/skills/lotan-supervisor-alerts/references/` (opened no-follow via existing `appendCoreReferenceLeaves` / `readCoreReference`).
2. Applicable 3-layer overlay files (when present as regular files):
   - Under each overlay root (`~/.lotan/overlay`, `<repoRoot>/.agents/overlay` skipped when `cfg.Repo.Mode == config.RepoModeStealth` matching `assetroots.Roots.SkipRepoLayer`, and `~/.lotan/repos/<key>/overlay`): `skills/lotan-supervisor.md`, `skills/lotan-supervisor-alerts.md`, immediate regular `.md` files under `skills/lotan-supervisor-alerts/references/`, and `overlay.toml` if it exists beside any matching skill entry.

`SupervisorSkill` is strictly separate from `Prompts.Supervisor` (which drives `[compact]` hard pane resets for `lotan-scheduler.md` / `lotan-drain.md`), so edits to `lotan-supervisor*.md` NEVER trigger a context wipe.

### 4.2 Baseline Persistence & Event-Stream Propagation

- **Tick report (`internal/scheduler/`):**
  - Populate `report.PromptsSupervisorSkill = s.Prompts.SupervisorSkill` in `Scheduler.tick` (`internal/scheduler/tick.go:95`).
  - Add `PromptsSupervisorSkill string` (`json:"prompts_supervisor_skill"`) to `TickReportDocument` (`internal/scheduler/document.go:38`, directly after `PromptsSupervisor`), updating `document_test.go`. Because `conductor.fanOut` embeds `TickReportDocument` under `"report"` in `reports.jsonl`, both `lotan tick --json` and `reports.jsonl` carry it automatically.
- **Hub Protobuf & SSE (`proto/lotan/hub/v1/hub.proto`, `internal/hubclient/state.go`):**
  - Add strictly additive field to `message RepoState`:
    ```protobuf
    // SHA-256 content fingerprint of the supervisor skill surface; empty when absent.
    string supervisor_skill_fingerprint = 4;
    ```
  - Keep `hubversion.Min()` unchanged (proto3 unknown fields are ignored cleanly by older hubs and clients).
  - In `hubclient.StateSource.Compose` (`internal/hubclient/state.go:72`), set `SupervisorSkillFingerprint: prompts.Resolve(s.Config).SupervisorSkill`. Because `hubclient`'s `sameState()` compares `RepoState` with `proto.Equal` ignoring only `ComposedAt` and `Board.GeneratedAt`, any skill fingerprint change triggers an immediate `ConnectRequest_State` push → Hub `ChangeState` → SSE `event: state` (`GET /api/v1/events`).
- **Per-conductor baseline across reload re-execs (`internal/conductor/serve.go`, `internal/cli/fleet.go`, `internal/supervisor/`):**
  - Keep `internal/conductor` free of `internal/supervisor` / `hubserver` / `grpc` imports: `conductor.serve` delegates baseline read/compare/write + delivery through the optional `Seams.NotifySupervisorSkill(digest string) error` callback wired in `internal/cli/fleet.go` (or a small stdlib-only baseline helper in `internal/conductor` plus delivery seam).
  - Persist last-seen `SupervisorSkill` digest in `<stateDir>/supervisor-skill-fingerprint` (private `0600` regular file, atomic temp+rename).
  - On first sighting (file absent or empty): write `report.PromptsSupervisorSkill` as baseline; emit NO direct pane brief (prevents spurious first-start refresh).
  - On subsequent ticks (including across `lotan update` / reload re-execs): when `SupervisorSkillChangedFrom(baseline)` is true, invoke `Seams.NotifySupervisorSkill(report.PromptsSupervisorSkill)`. Update the baseline file once delivery succeeds (or when no live same-host supervisor is registered); if a pane write fails transiently, keep the old baseline so the next tick retries while host-level dedup skips any supervisor that already received the brief.

### 4.3 Local Supervisor Registry & Cross-Conductor Direct Pane Brief (`internal/supervisor`)

New leaf-ish package `internal/supervisor` (importing `internal/config`, `internal/fspath`, `internal/hubpb`, `internal/hubserver`, `internal/multiplexer`, `internal/netutil`, `golang.org/x/sys/unix`):

- **Local registry (`~/.lotan/supervisor/registry.json`, `0600`, `flock` on `registry.lock`):**
  ```json
  {
    "schema_version": 1,
    "supervisors": {
      "<supervisor_id>": {
        "supervisor_id": "host:term-1",
        "host": "host",
        "terminal_id": "term-1",
        "terminal_machine": "local",
        "mux_backend": "herdr-core",
        "session": "",
        "last_seen": "2026-12-16T04:30:00Z"
      }
    }
  }
  ```
  Entries older than `StaleAfter` (20 minutes — 2× the 10-minute supervisor heartbeat cadence) are ignored at discovery time and pruned on write.
- **Discovery on skill change:** Merge live same-host supervisors (`host == localHost`, `terminal_machine == "local"`, `terminal_id != ""`) from:
  1. Local registry `~/.lotan/supervisor/registry.json` (preferred for `mux_backend`/`session` metadata on matching `supervisor_id`s), and
  2. Hub `GET http://<hub>/api/v1/supervisors` (only when `[server] enabled == true`; bounded 3s timeout via `netutil.NewHTTPClient(3*time.Second, true)`, bearer token from `[server] token_file`, never echoing token; filter `status == SUPERVISOR_STATUS_LIVE`; Hub-only entries with empty `MuxBackend` fall back to the conductor's bound non-headless mux client).
- **Cross-conductor deduplication (`~/.lotan/supervisor/skill-briefs.json`, `0600`, `flock` on `skill-briefs.lock`):**
  - Maps `supervisor_id` → `{digest, briefed_at}`.
  - Under the host lock, if `briefed[supervisor_id].digest == digest`, skip `WriteChars`. Thus when N repo conductors on one host observe the same updated skill digest (e.g., after a host-wide release install), only the first conductor writes to the supervisor pane.
  - Record `briefed[supervisor_id] = digest` ONLY after `WriteChars` returns `nil`.
- **Notice text & delivery (`internal/herdrcore` + `internal/supervisor`):**
  - Fixed, untrusted-input-free one-line notice carrying only the 12-char hex digest prefix:
    `lotan: supervisor skill updated (<digest12>) — soft refresh in place: re-read .lotan/skills/lotan-supervisor.md and re-run lotan supervisor alerts --json (do not reset context)`
  - **`herdr-core` safety contract (`internal/herdrcore`):** Add `LabelSupervisor = "lotan.supervisor"` and `SetSupervisorLabel(paneID, supervisorID string) error` to `herdrcore.CLI`, and permit `WriteChars` when `rec.Labels[LabelFleet] != "" || rec.Labels[LabelSupervisor] != ""` (keeping terminals lacking both labels refused, preserving `TestWriteCharsRefusesTerminalsOutsideAnyFleet`).
  - Delivered via `multiplexer.Client.WriteChars(terminalID, notice)` (using the conductor's bound non-headless mux when its backend matches `entry.MuxBackend` or when a Hub-only entry has empty `MuxBackend`, or resolving the matching backend client; never calling reset/clear/Ctrl-C). Failures log one warning via `Seams.Notify` and never fail the tick.
- **Conductor wiring (`internal/conductor/conductor.go`, `serve.go`, `internal/cli/fleet.go`):**
  - Add optional seam `NotifySupervisorSkill func(digest string) (delivered bool, err error)` on `conductor.Seams` (nil in tests that don't exercise it → baseline simply records and advances; baseline read/write kept stdlib-only inside `internal/conductor` so `internal/conductor` never imports `internal/supervisor` or `hubserver`).

---

## 5. Secondary Skill & Provider Reference Contract

### Files & `go:skills:lint` / `go:context:lint` Compliance

1. **`.lotan/skills/lotan-supervisor-alerts.md`** (new core skill):
   - YAML frontmatter:
     - `name: lotan-supervisor-alerts`
     - `description:` concise third-person description (~220 chars) naming trigger ("Poll configured alert sources, diagnose firing alerts, file deduplicated beads, and admit safe drains on behalf of lotan-supervisor") and exclusion ("Not for direct model invocation; load only when lotan supervisor alerts --json reports active: true.").
     - `disable-model-invocation: true`
   - Rendered adapter `.agents/skills/lotan-supervisor-alerts/SKILL.md` (via `mise run go:adapters:render`) automatically carries `disable-model-invocation: true` (`internal/adapters/skill.go:82-84`), so passive session context cost is **0 bytes** (`lotan context audit` excludes hidden skills) and `owned-pair-integrity` passes cleanly.
   - Canonical XML sections in exact order (`internal/skillstd/standards.toml:21-28`): `<when-to-use>`, `<inputs>`, `<workflow>`, `<outputs>`, `<stop-conditions>`, `<references>`, kept under 250 body lines.
   - Zero hardcoded MCP server names (reads `server`, `channel_patterns`, `exclude_channels`, `target_repo`, `channel_repos`, `drain_mode`, `max_drain_priority`, `parent_epic`, `state_file` from `lotan supervisor alerts --json`).
   - Core workflow:
     1. **Source dispatch & channel matching:** Select provider reference (e.g., [`discord-mcp.md`](./lotan-supervisor-alerts/references/discord-mcp.md) for `provider == "discord"` + `transport == "mcp"`). Match channels with `channel_patterns` minus `exclude_channels`.
     2. **Incremental watermark polling:** Read `state_file` (`~/.lotan/supervisor/alerts-state.json`). Poll messages newer than `last_message_id` (or `now - lookback_hours` on cold start). Advance watermark atomically (`0600`) after processing each channel.
     3. **Deduplication & state classification:** Before filing, query target repo open beads with `bd list --label alert --status open,in_progress,blocked --json` (scoped to `target_repo` or `channel_repos` match). If a matching open bead exists for `(alertname, target_repo)`: append a concise occurrence/resolution comment (and escalate status/priority if flapping or worsened) instead of filing a duplicate. Classify each alert as `open`, `noisy`, `flaky`, or `flapping`.
     4. **Read-only diagnosis:** Inspect alert payload/annotations/runbook URL, target repo code/IaC, and read-only logs/cross-references. Never edit files or run live mutations inline.
     5. **Structured bead creation:** File in target repo with priority `P0`–`P3`, labels `alert` and `source:<name>` (plus guardrail labels when applicable), title `<alertname>: <concise summary>`, and structured body (status `open|noisy|flaky|flapping`, alert name & channels, affected files/root cause, first/last seen timestamps & occurrence count, cross-references).
     6. **Guardrails & drain admission:** Check target repo `[guardrails] never_unattended` (from `lotan --repo <target> config`). If the fix touches secrets, security policy changes, or destructive infrastructure actions (or matches any `never_unattended` label), add `needs-human` + the matching guardrail label and surface to the human — NEVER auto-drain. Otherwise honor effective `drain_mode`:
        - `"auto"` (and priority <= `max_drain_priority` when set): if `parent_epic` is configured, create bead with `--parent <parent_epic>` (ensuring the epic is drained if appropriate or noting it); otherwise run `lotan --repo <target> drain add <id> --note "alert: <channel> <alert>"`.
        - `"ask"`: file bead and prompt the human once to confirm drain admission.
        - `"bead-only"` (or priority exceeds `max_drain_priority`): file bead only; report in summary.
     7. **Alert Triage summary table (only when alert activity occurred):**
        `| Bead | Priority | Status | Alert & Channels | Diagnosis |` (omitted completely when quiet).
2. **`.lotan/skills/lotan-supervisor-alerts/references/discord-mcp.md`** (one-hop provider reference, linked directly from `lotan-supervisor-alerts.md`):
   - Documents the Discord MCP contract (`<server>:list_channels` returning `{guild_id, channels: [{id, name, kind, parent_id, parent_name, archived, is_thread, topic}]}`, `<server>:read_messages` with `channel_id`, `limit` 1..100, `after` decimal snowflake cursor returning newest-first messages with `id`, `timestamp`, `author`, `content`, `embeds`), pagination loop when `len == limit`, Grafana firing/resolved embed parsing, skipping archived/non-text channels, and atomic watermark advancement using the numerically largest snowflake ID processed.
3. **`.lotan/skills/lotan-supervisor.md`** (targeted surgical updates; currently 221 lines — keep net additions ≤ 29 lines to stay within `target_body_lines_max = 250` in `internal/skillstd/standards.toml`):
   - Startup & 10m cycle gate: run `lotan supervisor alerts --json` (and `lotan --repo <root> supervisor alerts --json` per managed instance when repo-local sources may exist); read and follow `./lotan-supervisor-alerts.md` ONLY when `enabled == true` and `active == true` (at least one enabled source).
   - Soft in-place refresh reaction (in `<workflow>`): when a `lotan: supervisor skill updated (...)` pane brief arrives OR `reports.jsonl` (`prompts_supervisor_skill`) / Hub SSE `state` (`supervisorSkillFingerprint`) changes from the last seen digest, do NOT reset context; re-read `./lotan-supervisor.md`, re-run `lotan supervisor alerts --json` (and per-instance checks), and reload or unload `./lotan-supervisor-alerts.md` accordingly.
   - `<outputs>`: include the compact Alert Triage table in wake/10m summaries only when alert activity occurred.
   - `<stop-conditions>`: clarify that the "Do NOT auto-file bug beads" rule applies to workflow gate friction, NOT to configured alert-watch triage under `./lotan-supervisor-alerts.md`.
   - Fix residual `~/.shachar/` paths on lines 20, 22, and 135 to `~/.lotan/`.

---

## 6. Failure Modes & Mitigations

| Failure mode | Behavior / Mitigation |
| --- | --- |
| Committed `.agents/lotan.toml` tries to enable alert watch or add a source | `refuseCommittedNonAllowlisted` fails `config.Load` before decode, naming the key and local layer; work/enterprise/stealth repos remain untouched. |
| Per-repo config disables a global source or overrides `target_repo` | `decodeSupervisor` merges per source name; omitted fields stay intact; disabled source is excluded from `active` calculation. |
| Unknown key typo inside `[supervisor.alerts.sources.<name>]` | `knownBelow` walks through `reflect.Map` into `AlertSource`, failing load naming the exact dotted key. |
| `lotan supervisor alerts` run outside any git repo | Falls back cleanly to `config.LoadSupervisorAlerts(home)` (`scope: "user"`), enforcing private `0600` user-global checks. |
| Corrupt or missing `~/.lotan/supervisor/alerts-state.json` | Missing starts from `lookback_hours`; corrupt is quarantined to `.corrupt-<ts>` with one warning and deduplicated against open `alert` beads. |
| Multiple conductors detect same skill update on one host | `~/.lotan/supervisor/skill-briefs.json` under `flock` deduplicates per `(supervisor_id, digest)` so only 1 `WriteChars` fires. |
| Conductor restarts or re-execs via `lotan update` | Persisted `<stateDir>/supervisor-skill-fingerprint` prevents spurious first-start notices while detecting real skill changes landed during the update. |
| Hub disabled (`[server] enabled = false`) or unreachable | Local `~/.lotan/supervisor/registry.json` supplies same-host supervisor discovery; Hub HTTP errors are non-fatal warnings; `reports.jsonl` still carries `prompts_supervisor_skill`. |
| Supervisor pane `WriteChars` fails (pane gone / mux error) | Non-fatal warning via `Seams.Notify`; tick succeeds; `(supervisor_id, digest)` is not recorded as briefed so next tick retries if pane returns. |
| Alert fix touches secrets / security policy / destructive infra | Matched against `[guardrails] never_unattended`; filed with `needs-human` + guardrail label; never auto-drained. |

---

## 7. Behavior-Driven Testing Strategy

Per `AGENTS.md` and `.agents/docs/gotchas/testing.md`, test observable behavior through public interfaces and native static validators — zero prose assertions, zero config-inventory tests, fakes only in `fake*.go`:

- **`internal/config`:** Behavioral tests for built-in defaults (`enabled = false`, empty `sources`), committed-layer refusal (every TOML spelling: table, dotted key, inline table, empty source table under committed policy), user-global + per-repo map-level source merge & per-source disable, unknown-key refusal inside `sources.<name>`, transport/provider/glob/priority/endpoint validation without echoing endpoint values, and `LoadSupervisorAlerts` private-file refusal.
- **`internal/prompts`:** Behavioral tests for `SupervisorSkill` digest covering core root, stealth `user-assets` core root, `references/*.md` changes, 3-layer overlay additions/edits, independence from `Prompts.Supervisor` (editing `lotan-supervisor.md` never moves `Prompts.Supervisor`), and `SupervisorSkillChangedFrom` baseline-first semantics.
- **`internal/supervisor`:** Behavioral tests for local registry upsert/prune/remove (`0600` private dir/file), stale entry filtering, merging local registry + mock Hub `GET /api/v1/supervisors`, cross-conductor `(supervisor_id, digest)` deduplication under concurrent callers, non-fatal `WriteChars` failure retry semantics, and zero untrusted text in notice lines.
- **`internal/cli` & `internal/scheduler` & `internal/conductor` & `internal/hubclient`:**
  - `lotan supervisor alerts --json` and text output in user scope (outside git), repo scope (inheriting `--repo` into `target_repo`), per-repo override merging, disabled/empty vs active states, and config-error exit 2.
  - `lotan supervisor heartbeat [--offline]` writing/clearing `~/.lotan/supervisor/registry.json` even when `[server] enabled = false`.
  - Updated `TestConfigGolden` fixtures + `TestTickReportDocumentPinsKeyOrderAndValues` (`prompts_supervisor_skill`).
  - `hubclient.StateSource.Compose` populating `RepoState.SupervisorSkillFingerprint` and `sameState` detecting fingerprint changes.
  - Conductor baseline-first persistence across simulated re-execs (no brief on first tick; one brief on changed digest; no re-brief on unchanged restart).
- **Native static validators (no hand-rolled prose tests):** `mise run go:generate`, `mise run go:adapters:render`, `mise run go:adapters:check`, `mise run go:skills:lint` (verifies frontmatter, canonical XML sections, 1-hop `references/discord-mcp.md` reachability, owned-pair `disable-model-invocation: true`, no path leaks), `mise run go:context:lint` (verifies 0 passive bytes added), `mise run go:lint`, `mise run repo:lint` (includes `buf lint` on `hub.proto`), and `mise run go:test`.
