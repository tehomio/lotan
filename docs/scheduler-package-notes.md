# Scheduler: package behaviour notes

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Overview](./scheduler.md) · [Go internals](./scheduler-go-internals.md)

Operator-observable behaviour (exit status, reported state, files on disk)
that belongs to one package and has no focused page of its own. Each
package's doc comments carry the full reasoning.

## `internal/cli`

- **Paths.** Any `~name` other than `~`/`~/...` exits 2 with a named message;
  a `--repo`/`--state-dir`/environment path through a dangling symlink exits 2
  with `ErrDanglingSymlink` (`cli_paths.go`).
- **Argv** is parsed by `github.com/spf13/pflag`. Single-dash long spellings
  are refused with 2; short help clusters (`-hh`) and help after a positional
  print help and exit 0; an undeclared option is worded
  "unrecognized arguments: --x", and only the first one is named; a trailing
  bare `--` on a command with no positional is refused with 2. A value option
  takes the next token whatever it looks like (`report --phase -h` journals the
  phase `-h`); an id-valued option still passes its own validation. Prefix
  abbreviations (`--rep`) are refused. The ledger beside `usage` in
  `internal/cli/argv.go` carries each case.
- **Run ids.** Every external-run command (`worker`, `report`, `pr`, `done`,
  `blocked`, `exhausted`, `brief`, `adopt`, `release`, `archive`) refuses a
  `--run` that would escape the state directory (a leading `..`, a bare `.`, or
  an embedded `/`) and, separately, the reserved scheduler run id
  (`validateRunID`, `internal/cli/runid.go`). `ask` and `answer` are
  scheduler-capable; `molecule --run` is recorded as `poured_by` unvalidated.
  The path-escape half is `config.ValidRunID`, which the scheduler also applies
  to bead ids read from bd before it opens a run for one.
- **JSON output.** Every `--json` payload (and `config`) is rendered by stdlib
  `encoding/json` (`SetIndent("", "  ")`, `SetEscapeHTML(false)`): non-ASCII is
  literal UTF-8, except DEL, the C1 block and every Unicode format character
  (bidi controls, zero-width, BOM, soft hyphen, tag characters), which
  `term.EscapeJSONControls` rewrites as `\uXXXX` as a terminal-safety escape
  over worker-controlled text. A value `encoding/json` refuses (a non-finite
  float) is a stderr diagnostic, `could not render JSON output: …`.
- **Terminal safety.** `questions` and `status` scrub terminal control
  sequences out of journal-backed question text (`term.ScrubTerminalText`);
  the `--json` payloads stay unscrubbed.
- `--version` prints the build version (`"dev"` for an unstamped build, stamped
  via `-ldflags "-X main.version=..."` by `.github/workflows/release.yml`).

## `internal/process`

Each captured stream is capped at 64 MiB; past that the command is killed and
fails with rc 127. When `process.Run` kills a command itself (timeout, or the
capture cap) it kills the command's whole process group, so background
helpers it spawned die with it — but only while the command's direct process
is still alive; anything left behind after a clean exit survives. The same
`Setpgid` detaches the child from the scheduler's own process group, so a
terminal Ctrl-C no longer reaches it directly. A child that exits leaving a
descendant on the inherited pipes returns its real exit code promptly. A
signal death reports `-1`. `Describe` caps the joined argv and the
stderr/stdout tail at 200 code points apiece and renders both quoted; every
adapter that surfaces a failed command (worktrees, refresh, beads, zellij,
limits, scheduler, health, compact) inherits that text. A `setup_command` runs
at the 60s package default, so one that hangs past it loses any daemon it
backgrounded to the group kill.

## `internal/worktrees`

`copy_paths` entries are validated by `filepath.IsLocal` before any symlink
resolution; any pre-existing target is refused; `Paths` joins `name_template`
and `root` with `filepath.Join` (lexical `..` collapse) and the containment
check refuses an entry that cleans to the worktree root; dangling symlinks in
the worktree path or in a `copy_paths` entry are refused as configuration
errors before any git runs. The name template supports only `{slug}` and
`{bead}`.

## `internal/worktreesweep`

`Plan` only reads, so it writes nothing: git runs with `GIT_OPTIONAL_LOCKS=0`,
so no read refreshes or writes an index, and the rest is `bd show`, the `gh`
merged-pull-request read and `/proc`. `Apply` takes a blocking exclusive
`flock` on `<git common dir>/lotan-worktree-sweep.lock`, then on the legacy
`shachar-worktree-sweep.lock`, and holds both for the whole pass, so two sweeps
(the loop's and `shachar worktrees --apply`, or an older binary's) never
overlap. It keeps a comment-receipt ledger,
`<git common dir>/lotan-worktree-sweep-commented` (the legacy
`shachar-worktree-sweep-commented` is read too and folded in on the first
write), so a saved-work comment is
posted on a bead once. It acts on trees first, then goal directories, then
scratch and empty directories, then hidden refs; before touching a tree it
re-reads the bead, the board, the in-use probe and the tree's identity, moves the
tree aside to `.lotan-sweep-<base>` beside it, re-reads it there and moves it
back on any change. Removal never forces, and a local branch is deleted only
while it still points at the classified or saved commit, so a commit made since
is never lost. One failure never stops the rest, and the pass ends with `git
worktree prune`. The sweep never pushes, fetches or deletes a remote branch.
When `/proc` cannot be read it fails closed for paths (every tree, goal
directory, scratch path and unmapped directory is kept `in-use`) but not for
hidden refs, which have no in-use check and still expire. The rule itself is in
[Worktree lifecycle](./scheduler.md#worktree-lifecycle).

## `internal/homemigration`

The Expand-only engine behind `lotan migrate-home`. It moves `~/.shachar` to
`~/.lotan`, `$XDG_CONFIG_HOME/shachar` to `.../lotan` and
`$XDG_STATE_HOME/shachar` to `.../lotan` (`~/.config` and `~/.local/state`
when the variables are unset; an absent tree is skipped) as one transaction.
`Preview` only reads, and lists every reason `Apply` would refuse: a symbolic
link, special file, foreign-owned object or mount point anywhere in a tree
(every open is `O_NOFOLLOW`), an existing destination, or a held `usage.lock`,
`hub-server.lock` or repository `loop.lock`/`scheduler.lock` in `~/.shachar` or
`~/.lotan`. `Apply` holds those locks throughout and runs `intent -> staged ->
originals-held -> committed`, journaled in
`$XDG_STATE_HOME/lotan-home-migration.json`: each tree is copied into a sibling
`.lotan-migrate-stage-<tx>` (renaming `SHACHAR_TELEMETRY_*` keys of the staged
`otlp.env` to `LOTAN_TELEMETRY_*`, and warning about a `config.toml` that names
`~/.shachar`, which it never rewrites), the original is renamed to
`<name>.pre-lotan-backup-<tx>`, and the stage is promoted with a no-replace
rename. An interrupted `Apply` resumes from the journal. `Rollback` parks each
new tree as `<name>.rolled-back-<tx>` (never deleting it) and renames the
originals back. Nothing is ever deleted except the package's own stage.

The command (`internal/cli/migrate_home_cmd.go`): `lotan migrate-home` previews
(read-only, exit 0, blockers listed), `--apply` runs the transaction and
`--rollback` undoes it (both exit 1 on a refusal or failure, 2 on usage such as
`--apply --rollback`); `--json` (or the global `--json`) prints the `Plan` or
`Result` as the `lotan.migrate-home/v1` document. It installs no telemetry,
since the state tree it moves holds the telemetry local log.

## `internal/archive`

A cross-device move falls back to a copy on `EXDEV` only; a rename onto an
existing directory is refused; copied files do not keep their timestamps; a
failed child copy stops the tree walk. `summary.json` is written `0o644` with
literal UTF-8 (control/format characters escaped as above) and carries
`otel_trace_id` and `otel_root_span_id`.

## `internal/baseline`

The archive is the source of truth; SQLite is a rebuildable derived cache.
`build` reads valid records or folds missing ones from the archived journal,
summary and folded usage. Backfill publishes only when `record.json` is absent;
`--no-write` still rebuilds SQLite. Invalid inputs are counted as skips and
unavailable fields as gaps. The journal remains authoritative for `run.summary`;
omitted `step_durations` differs from an empty object. The v2 cache reader
refuses v1; rebuild it normally from the archive. See the [baseline operator
commands](./scheduler.md#run-records-and-workflow-baseline).

## `internal/runrecord`

The pure fold consumes journal evidence and supplied inputs, without file,
network or clock access. Its fingerprint hashes sorted, deduplicated observed
components in canonical JSON; null and an observed empty file list differ.
Drift is excluded from the hash. See [run records](./scheduler.md#run-records-and-workflow-baseline).

## `internal/config`

A config layer inside an unreadable directory is skipped. An integer too
large for `int64` is refused. `~name` forms other than `~`/`~/...` are refused
in `state_dir` and the config env var path. A malformed glob bracket in a
watched pattern is refused at load (`fspath.ValidatePattern`). A local layer is
refused while git tracks any entry a filesystem may resolve to `.scheduler/`
(any case or Unicode folding, invisible characters, trailing dots/spaces, 8.3
short names), and warns when git cannot answer.

## `internal/prompts`

A degenerate `"."` / `"./"` pattern is declined; an unreadable absolute path
is not watched; a FIFO folds in an unreadable marker; a file past 16 MiB is
refused rather than read; matched files are ordered by byte-wise sort.

## `internal/health`

The journal's `"error"` and `tick_recovered`'s `"last_error"` carry Go's `%T`
type name and message; `"traceback"` carries an `errors.Unwrap` chain of
message text.

## `internal/refresh`

A `[worktree] base_ref` beginning with `-` is refused before any git runs:
`Fetch` refuses the derived remote (so `--upload-pack=<cmd>` can never reach
git) and `Refresh` refuses the whole ref with a message naming the config key.
A run's worktree path is used verbatim.

## `internal/worker`

A journal append that fails costs the line and nothing else: the wrapper
reports it on stderr and the agent runs on. `worker.failed`'s `"error"`
carries Go's `*exec.Error` text, folded to `RunState.Failure`. A
signal-terminated agent reports the negative signal number (SIGTERM is `-15`,
exit status 241).

## `internal/model`, `internal/journal`, `internal/events`

An integer field holding anything but an int64 JSON integer literal keeps its
previous value; a `seq` must be an int64 JSON integer literal or the line is
skipped; bare `NaN`/`Infinity` tokens make a line invalid. A container in a
string field renders `""`; a bool renders `"true"`/`"false"`. Journal lines
split on `\n` only, trimmed by `bytes.TrimSpace`. A lone-surrogate escape
(`\udcff`) decodes to `U+FFFD` (`encoding/json`), so a worktree path holding
invalid UTF-8 does not round-trip through the journal: `dropWorktree` reports
it removed while the real worktree survives, and refresh silently skips it.

## `internal/beads`, `internal/github`, `internal/zellij`

- **beads:** a bare top-level JSON scalar, or a record field of the wrong type,
  is refused with a named `errs.Beadsf` naming the command.
  `beads.ErrNotFound` matches `Show` and `ShowBounded` only for an empty `bd show`
  result or a failed one whose output says "no issue found"; a transport failure
  never matches.
- **github:** an absent, null, non-numeric or beyond-`int64` `"number"` reads
  as no pull request; a bare top-level scalar degrades to no records.
  `github.BranchMerged` is the exception to that degrade-on-failure rule: it
  returns an error for any unreadable answer (and for a non-github.com origin),
  so a caller never reads a failed `gh` call as "not merged".
- **zellij:** an unparseable `tab_id` or pane id, a missing pane `id`, or a
  wrong-typed field returns a named error; a null `is_selectable` means
  selectable.

## `internal/naming`

`bead_id_pattern` is compiled by Go's RE2 `regexp`: backreferences and
lookaround are rejected.

## Text handling

shachar uses stdlib `strings`/`unicode`: U+001C–U+001F are not whitespace;
only `"\n"` and `"\r\n"` end a line, except in `health.Describe` and
`reload`'s "does not start" probe text, which cut at every Unicode line break
(`term.IsLineBreak`) and then scrub with `term.ScrubTerminalText`. A bead
label that still carries a control character after trimming matches no label
rule and fails closed. A fleet registration name must pass
`fleets.NormalizeDomain`, which also refuses control characters and the Unicode
bidi controls; `fleets.RequireTabBase` refuses C0, DEL, C1 and the bidi controls. Case folding uses Go's simple
mapping. The code-point truncation helper is `term.Head`.

## `internal/limits`

A size string's digits are ASCII-only; a byte count exceeding `int64` is
refused and derives no ceiling; `ParseSize` is exact (`big.Rat`), and a count
that truncates to zero derives no ceiling; a magnitude longer than 40 digits
is refused (an O(n²) parse-cost bound). `ParseMemoryStat` and
`ParseControlSize` drop a value exceeding `int64` as unparseable. `ScopeProbe`
and the slice detail carry `Describe` text.

## `internal/conductor`

On the fatal service, `serve` still publishes a final `TICK FAILED` document
to the fleet's `reports.jsonl` before returning the error, so followers see
the outage's last service. A `reports.jsonl` record's nested `report` object
prints its keys in the typed document's declaration order; the record's own
top-level keys are sorted.

## `internal/fleets`

The registry holds the one registration per repository. It may carry `max_priority` (0–4, from
`shachar attach --max-priority`), `home_pane_session` (the zellij session its
`home_pane_id` was stamped in; a registration stamped in a foreign session is
served headless) and `loop_pid` (the stale-loop check for a `source = "loop"`
fleet). `shachar status` shows a fleet without a cutoff as `(global)`.

## `internal/compact`

`Outcome.Describe` renders the reset reason, the error list and the
closed-bead list quoted.

## `internal/adapters`

`Render` renders the harness adapters and is pinned byte-identical to the
committed adapters by oracle tests. There is no Python renderer: the
repository check is `mise run go:adapters:check`, which writes no tracked file
and exits non-zero naming each stale, missing or obsolete rendered adapter, and
`mise run go:adapters:render` writes the current adapters and removes obsolete
ones. On inputs the committed tree does
not exercise, `Render` rejects any extra brace in an output pattern beyond the
one `{name}`, accepts `{name}` mid-path-component, treats `\w` as ASCII-only,
refuses an expanded output path that is not already clean, and refuses an
output path that would overwrite a payload asset. CRLF in `adapter.toml` and
CRLF or a lone CR in a template are normalised to LF before rendering.
`RenderWithOverride` is `Render` with the repository tier-ladder override
(`.agents/tiers.toml`) applied over the default ladder; a persona with a tier
gets the ladder's default-provider model and effort in its frontmatter. Every
persona in the persona set must have a tier; `adapter.toml` carries no
per-persona model or effort (its `[persona.pi.<name>]` tables carry
`excludeTools` only), so there is no legacy binding for an untiered persona.
`RenderRepo` renders the repository overlay; `RenderRepoLayered` also composes
the global and home-local overlay layers, inlining `append` and `override`
bodies into the target adapter (see
[Overlay layers and modes](./agent-tooling.md#overlay-layers-and-modes)).

## `internal/reload`

Restarts the scheduler's own process when its binary or configuration
changes. A reloading loop force-flushes telemetry before executing the new
image (flushed, not shut down, so a failed exec leaves telemetry working).

## `internal/terminate`

`ReleasePane` (the reap path and `shachar release`) signals a recorded wrapper
pid only after a tie check: the pid is opened as a pidfd
(`internal/terminate/pidfd_linux.go`) and signalled only if its
`/proc/<pid>/environ` names the pane through the active backend's pane
variable — under zellij `ZELLIJ_PANE_ID` (→ `terminal_N`) when
`ZELLIJ_SESSION_NAME` equals the bound session; under herdr `HERDR_PANE_ID`
when `HERDR_SESSION` equals the bound session (the default session exports
none, so an unbound client matches only a pid with no `HERDR_SESSION`). Only
those four variables are read. The signal goes through the pidfd, so a reused
pid is never signalled; where pidfd is unavailable (`ENOSYS`, `EPERM`) it
falls back to a pid-addressed kill after the check. An untied pid is never
signalled; the pane is closed instead and the reap path reports
`closed pane P directly (<reason>)` — `wrapper N is already gone` or
`wrapper pid N is not tied to pane P`. Linux only, failing closed elsewhere.

## `internal/tracker`

The one place shachar commits the bd tracker, behind
`shachar tracker commit`. It reads the identity through
`config.ReadTrackerIdentity` (the committed one, else the home-local layer's;
a contradicting home-local identity is `identity-invalid`) and refuses an
absent one (`identity-missing`).
In the server shape it skips the commit only when its dirty-gate query succeeds
and shows no table other than `config` dirty (a failed or unparseable gate still
commits), checks the probe against the committed host, port and database, never
pushes, and re-reads a commit whose result is unknown through the same gate. In
the local shape it makes a best-effort local commit and uses no push, pull,
origin or credential. A probe whose mode contradicts the shape is
`shape-mismatch`. The `interval` point commits and never pushes.
`internal/beads` reuses its transport-marker taxonomy
(`tracker.TransportOutput`) to recognize a scheduler claim whose outcome is
unknown.

## `internal/usage` and `internal/throttle`

The usage throttle is described in [Usage throttle](./scheduler-usage-throttle.md).
In API billing mode (`[usage] mode = "api"`) nothing of the usage throttle is
built: no ledger, usage seam or selector exists, so the fleet is not throttled by
usage at all, while host-pressure sizing stays. The `[usage]` table is still
validated in full at load, and `shachar config` shows its `mode`. In subscription
mode, while no usage rate has ever been detected, the fleet runs unthrottled at
full width, except: with the rate no longer detected, a recorded halt holds until a fresh account reads below 95%
or, with none fresh, its recorded reset passes and every reading is below
95%; a throttled level holds until a reading the level rule lets replace it
arrives or its recorded binding reset passes; pending handoffs and
resume-first still apply; and reconcile never re-adopts a pane an earlier
forced handoff retired. The tick report (`--json` and `reports.jsonl`)
carries `stuck_handoffs` (forced handoffs left pending on a pane the scheduler
never closes; each entry has a machine `kind`, `not-worker-pane` or
`home-pane`, beside its prose `reason`), rendered as a "HANDOFF STUCK" block,
and `pauses` (rendered as `PAUSED` lines; see [Pause](./scheduler-pause.md)).
The same state is journaled by `run.handoff_stuck` / `run.handoff_unstuck` and
shown by `status` (`stuck_handoffs`, plus per-run `handoff_stuck`,
`handoff_stuck_kind`, `handoff_stuck_reason`). The throttle discovers and
levels each `auth_keys` provider and halts only when every discovered provider
is halted; within a provider it pools every member of that provider's
effective stock rotation, resolved credential-free from the stock policy. The
conductor holding the user-wide lease, elected lease-first
(`internal/usagewriter`, which also reads and writes the diagnostic
usage-writer record), samples the members and publishes the user-wide snapshot, and every conductor
reads that snapshot back (see
[Several subscription accounts](./scheduler-usage-throttle.md#several-subscription-accounts)
and
[Reading the usage snapshot](./scheduler-usage-throttle.md#reading-the-usage-snapshot)).

## Telemetry

`internal/telemetry`, `internal/journalotel` and `internal/sessiontrace` emit
OpenTelemetry traces, logs and metrics to an OTLP endpoint, over HTTP
(`http/protobuf`, the default) or gRPC (`grpc`), when one is configured, and
nothing when none is.

**Configuration source: the user telemetry configuration file**
(`$XDG_CONFIG_HOME/lotan/otlp.env` when `XDG_CONFIG_HOME` is absolute, else
`~/.config/lotan/otlp.env`; the legacy `shachar/otlp.env` beside it is read, and
rewritten in place, while no `lotan/otlp.env` exists; mode 0600, holding `OTEL_EXPORTER_OTLP_ENDPOINT`,
`OTEL_EXPORTER_OTLP_PROTOCOL` and `OTEL_EXPORTER_OTLP_HEADERS`, and optionally
the per-signal `OTEL_EXPORTER_OTLP_{TRACES,METRICS,LOGS}_ENDPOINT` and the
file-only `SHACHAR_TELEMETRY_DISABLED`, `SHACHAR_TELEMETRY_SIGNALS_OFF`,
`SHACHAR_TELEMETRY_RESOURCE_ATTRIBUTES`,
`SHACHAR_TELEMETRY_RESOURCE_ATTRIBUTES_ADD` and
`SHACHAR_TELEMETRY_LOCAL_LOG_MAX_BYTES`, each of which may instead be spelled
`LOTAN_TELEMETRY_*` — one key under both spellings is a `duplicate-key`
refusal — plus `LOTAN_TELEMETRY_NAMESPACE`), which every shachar process reads
once at start and never copies into its own or a child's environment. The
standard `OTEL_*` environment wins per key, per-signal endpoints included; the
per-signal headers and TLS variables and `OTEL_SDK_DISABLED` are read from the
environment only, and `OTEL_SDK_DISABLED=true` disables telemetry, local log
included. **The disabled marker beats the environment:** an accepted file
carrying `SHACHAR_TELEMETRY_DISABLED=true` exports nothing whatever `OTEL_*`
variables are set; the process instead writes all three signals, through the
same processors, bounds and scrubbing, to a rolling local OTLP JSON-lines log
(`traces.jsonl`, `metrics.jsonl`, `logs.jsonl` in
`$XDG_STATE_HOME/lotan/telemetry`, else `~/.local/state/lotan/telemetry`, each
under `shachar/` instead while only that legacy tree exists;
directory 0700, files 0600; size-rotated, total capped at
`SHACHAR_TELEMETRY_LOCAL_LOG_MAX_BYTES`, 100 MiB by default, 0 writing
nothing) and opens no socket. A signal listed in
`SHACHAR_TELEMETRY_SIGNALS_OFF` is not exported even when the environment
names an endpoint for it. Configured resource attributes from the file are
added to (`_ADD`, only where absent) or set on
(`SHACHAR_TELEMETRY_RESOURCE_ATTRIBUTES`) the resource of every signal,
exported or logged locally. The full rules are R13 in the
[observability contract](../.agents/docs/reference/shachar-observability.md#user-telemetry-configuration-file-r13).
A refused file (a symlink, not a regular file, foreign-owned, any group or
other permission bit, over 16 KiB, a repeated key, an unknown line, the marker
together with an `OTEL_EXPORTER_OTLP_*` key or `SHACHAR_TELEMETRY_SIGNALS_OFF`,
a malformed `SHACHAR_TELEMETRY_*` value, out-of-bounds resource attributes, or
headers paired with an endpoint that is neither `https://` nor `http://` to a
loopback host with no userinfo — `cleartext-endpoint`) contributes nothing (it
never enables the local log) and costs one stderr line naming its path and the
broken rule, never a value. Headers are never sent through an
HTTP redirect.

**Per-repository isolation.** Before installing telemetry every command
resolves the repository's effective `[telemetry] enabled`
(`config.ResolveTelemetryPolicy`). When it is `false` — a committed `false`
always wins, a committed `true` never overrides a user-global `false` — the
process reads no OTLP file and opens no socket, even with
`~/.config/shachar/otlp.env` configured. If the policy cannot be determined
(an unsafe config layer or `otlp.env`) telemetry fails closed to disabled,
silently. A private `~/.shachar/repos/<key>/otlp.env` (same 0600 / owner /
no-symlink rules) replaces the user-global file for that repository; the Lotan harness reads the same file when `LOTAN_OTLP_CONFIG_FILE` (else the legacy `SHACHAR_OTLP_CONFIG_FILE`) names it
(absolute path; `telemetry.WorkerPolicyEnv` builds that environment, exporting both
variables, and sets `OTEL_SDK_DISABLED=true` for a disabled repository).

**Telemetry namespace.** `[telemetry] namespace` (`"tevel"`, the default, or
`"lotan"`) reaches `telemetry.Options.Namespace` and names every signal
(`internal/telemetry/namespace.go`, `telemetry.NewSchema`). Under `tevel`
nothing changes: `service.name="shachar"`, `service.namespace="tevel"`,
`tevel.shachar.version` and every `tevel.*` metric and attribute. Under
`lotan` the same signals carry `service.name="lotan"`,
`service.namespace="lotan"`, `lotan.version` and `lotan.<suffix>` for every
`tevel.<suffix>` metric and attribute key; `gen_ai.*`, `service.*` and
`outcome` never change, and `OTEL_SERVICE_NAME` still wins over the default
service name. Callers keep the canonical `tevel.*` constants: the providers
rename spans, events, logs, instruments and points on the way out.
`shachar init` writes the user file's file-only keys as `LOTAN_TELEMETRY_*`
(plus `LOTAN_TELEMETRY_NAMESPACE=lotan`) under `lotan` and as
`SHACHAR_TELEMETRY_*` otherwise. `WorkerPolicyEnv` exports
`LOTAN_TELEMETRY_NAMESPACE` to every worker, and `WorkerEnv` spells the
worker's identity resource attributes the same way; the Lotan extension takes
its namespace from `LOTAN_TELEMETRY_NAMESPACE`, else the user file's
`LOTAN_TELEMETRY_NAMESPACE`, else `tevel`, hands subagents a
`lotan-telemetry/1` (`lotan_version`) or `tevel-telemetry/1`
(`shachar_version`) binding accordingly, and reads either binding.

**Proxy and private CAs.** OTLP exporters and the usage poller build their
HTTP clients with `internal/netutil`: the proxy comes from `HTTP_PROXY`,
`HTTPS_PROXY` and `NO_PROXY`, and PEM bundles named by `LOTAN_CA_BUNDLE`
(legacy `SHACHAR_CA_BUNDLE`, read only while `LOTAN_CA_BUNDLE` is unset),
`SSL_CERT_FILE` and `REQUESTS_CA_BUNDLE` are merged into the system roots.
Verification is never disabled, redirects stay refused, and an unreadable
own CA bundle fails every request rather than weakening trust.

**Notifications.** `internal/notify` delivers `[notifications]` events (today
`shachar ask` sends `ask`) over a desktop notification (`osascript` with the
text passed as argv, never spliced into the script, on macOS; `notify-send` on
Linux), a Slack, Teams or `shachar.notify/v1` JSON webhook, and/or a custom
`command` that receives the JSON on stdin. Webhook URLs come from
`webhook_url_env` in preference to `webhook_url`, must be https (or loopback
http), and go through `internal/netutil` with redirects refused. Every send is
bounded by 5 seconds and never fatal: a failure prints at most one stderr line
naming the channel and a fixed reason, never the URL, a secret or command
output, and never fails or delays recording the question.

**The file is written by `shachar init`'s telemetry step**: after its asset
step `init` reads the `[telemetry]` source table, reads the gateway ingest
token with the operator's existing Vault session (`vault kv get`, never a
login or prompt, never on a command line), writes the file atomically, and
reports `telemetry: configured (<host>, source vault|existing)` or
`telemetry: not configured (<reason>)`; it never changes `init`'s exit status,
and `verify` reports the file's status informationally. **The `[telemetry]`
table is local-only**: the committed `.agents/scheduler.toml` that sets any of
its keys is refused at load, and the repository-relative local layer may
carry them only while git confirms it is untracked (see
[Configuration](scheduler-configuration-zellij-1.md#configuration)). In this
repository `mise run init` seeds tevel's table once into the home-local layer
(`shachar init --seed-local-telemetry`; the `local_config` path of `shachar
config --paths`, outside the checkout). `.scheduler/otel.env` is retired
(history: delete it in the primary checkout, stop sourcing it, and restart the
loop; nothing reads it any more).

**Events and environment.** `run.claimed` and `run.revived` carry `trace_id`,
`prev_trace_id` and `prev_span_id`; `run.claimed` also carries `drain_epic`
(the drain entry the run was admitted under), `focus_epic` and `focus_trace_id`
under an epic drain, and `epic` and `epic_root` when the bead has an ancestor
epic. The drain-entry event `focus.set` carries `trace_id`; `focus.cleared`
carries `kind` (`drained` or `cleared`). The worker environment gains `TRACEPARENT`,
`OTEL_RESOURCE_ATTRIBUTES`, `TEVEL_SCHEDULER_USAGE_FILE` and
`TEVEL_SCHEDULER_SPAWN` (the per-spawn token the own-run guard checks on
parking reports — a guardrail, not authentication; see
[Human input](./scheduler-input-failures-1.md)). The usage file key is set last
in the child's environment, and a stale usage file is removed before the
spawn. The usage file is folded at most once: the wrapper, and the scheduler
when it reaps a run whose bead closed or forces a usage-throttle handoff, each
claim it by renaming `worker-usage.json` to `worker-usage.folded.json` before
reading it, and only the side whose rename succeeds appends `worker.usage`.
Reap and a forced handoff each wait up to 3 s after signalling a worker for
the file, then fold a leftover as `worker.usage` (actor `scheduler`) before
`run.reaped` or `run.released`. The archived run directory keeps
`worker-usage.folded.json`.

**Process lifecycle.** A reloading loop or conductor force-flushes telemetry
before re-executing itself (bounded, never fatal). Metric exports carry
`service.instance.id=<hostname>:<pid>` on the meter resource, so each shachar
process has its own Mimir series (`instance` label); a same-PID re-exec keeps
that identity. Dashboards read live gauges with `max without (instance)`.
Telemetry is never fatal: a
configuration or export failure is at most one stderr line. The operator
surface is the Grafana dashboard uid `shachar-fleet`, which filters by its
`$drain` variable over `tevel_drain_epic` and is specified by
[`openspec/specs/shachar/dashboard/spec.md`](../openspec/specs/shachar/dashboard/spec.md).

**Operator-facing behaviour.** Each tick emits a span `tick` only
when it spawned, reaped, released or revived a run, or failed; idle ticks
emit none. A tick span carries `tevel.tick.spawned`, `tevel.tick.reaped`,
`tevel.tick.released`, `tevel.tick.revived` counts and links to each touched
session's `run` span; its error text is scrubbed. Every finished session emits one
`run` span at reap (`reaped`), at release via `dead_worker` (`released`,
`dead_worker`), `throttle_handoff` (`released`, `throttle_handoff`) or on
spawn failure (`released`, `spawn_failed`) — always before archive. A lost run
that revive respawns finishes its session in that tick (lost, run span ERROR)
before `run.revived` opens the next one. For traced lost runs, each incremental
span batch is checkpointed in the run directory's private
`lost-span-watermark.json` (trace ID and journal sequence) before submission;
subsequent lost folds restore that trace-scoped cutoff, including after a
scheduler restart, so a closed span is not replaced by an incomplete version.
A missing or different-trace checkpoint is ignored; unreadable or invalid
checkpoints are reported and the in-memory watermark is used. If checkpointing
fails, that batch is not submitted and remains eligible for retry. This is a
best-effort duplicate-avoidance checkpoint, not an OTLP delivery receipt:
process exit after checkpoint but before submission can lose the batch, and
successful submission does not guarantee backend receipt. Manual release via
`shachar release` also emits the final fold with outcome `released` unless the
run was already finished or parked; `shachar archive` alone emits nothing. A
release while a conductor runs may re-export stage and wait spans with
identical span ids; metrics are not double counted. `tevel.session.release_reason`
is the fixed kind, never free text. The scheduler drops a run's in-memory
watermark and parked-session entry once its directory leaves the board, so a
long-lived conductor's memory stays bounded. A parked session finishes once per process
with outcome `parked`, keeps its claim, is never archived, and its later
revive opens a new session linked to the previous one. Active runs fold
incrementally each tick to drive the live run gauges; a run with an
unreadable journal is skipped that tick. The spawn phase sets only
`tevel.scheduler.candidates`; host memory and drain gauges are set once per
serviced conductor rotation, or once per direct tick when no fleet is registered.
The measured `tevel.host.memory.total_mb` heartbeat is not observed until the
process image publishes its first run snapshot at the end of a tick, including
an empty snapshot; it remains eligible after the last run ends. Other sampled
host gauges are not gated. This prevents a same-PID re-exec from advancing the
memory heartbeat ahead of its old run series during startup; it does not extend
the backend's lookback if a tick fails or takes too long. Each
drain span and its duration point are emitted exactly once
by the process appending the record that closes it. Every stuck forced
handoff is also a WARN log each tick,
`forced handoff stuck: run <run> pane <pane> (<kind>): <reason>`; notify
messages are mirrored as WARN logs. The usage gauges update after every snapshot read:
`tevel.subscription.usage_ratio` carries one series per window for each
`fresh` or `stale` subscription account (`tevel.usage.account` is the
account's verified member label, never a credential; a member labelled `pool`
has no per-account series; a stale window whose reset has passed reads 0),
plus the pooled series under account `pool`;
`tevel.subscription.account_state` carries one series per pooled account and
provider with its `tevel.usage.state`, so an equal label in two providers is
two series; both carry `tevel.usage.provider`, and the pool series is one per
provider.

## Drains, pause and the hub dashboard

- **Drains** keep a list of concurrent entries, journalled as `focus.set`
  events (a one-bead drain adds `drain_kind` `bead`); `focus.bead_allowed`
  carries `epic`. A mode-add `focus.set` may carry `max_priority` (0–4) and
  `update` (replace only that drain's ceiling). A ceiling drain the scheduler
  retires journals `focus.cleared` with `kind` `drained` and `above_ceiling`.
  The tick report's `focuses` entries carry `max_priority`, `above_ceiling` and
  `pulled_in`. Epic drains close finished epics bottom-up, journalling
  `epic.closed {epic, reason, focus_epic}` and the tick action `epic-closed`.
  See [Drains](./scheduler-drains.md) and
  [Finished epics are closed](./scheduler-lifecycle-selection.md#finished-epics-are-closed).
- **Pause**: `pause.set` / `pause.cleared` in the `_scheduler` journal, folded
  into `Board.Pauses`; a paused fleet admits nothing while every other phase
  runs. See [Pause](./scheduler-pause.md).
- **Hub dashboard** (`shachar-server`): `internal/webview` maps the board to the
  view the conductor's hub client (`internal/hubclient`) pushes to the hub; the
  client makes the only two journal writes, `input.answered` and
  `research.requested`, and relays hc terminals through `internal/hcrpc`. The research flow
  adds `research.requested`, `research.dispatched` and `research.withdrawn`
  (folded into `Board.ResearchRequests`), the `workflow` key of `run.claimed`
  (`build` or `research`) and the informational `reason` of
  `run.bead_closed`. See [Hub dashboard](./scheduler-web.md).
