# Scheduler: Multiplexer backends: herdr

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler-configuration-zellij-3.md) · [Overview](./scheduler.md) · [Next →](./scheduler.md)

## Multiplexer backends

`shachar` drives its panes through one backend-neutral contract,
`internal/multiplexer`, with two adapters behind it: `internal/zellij` and
`internal/herdr` (a client for the herdr 0.9.5 CLI). The scheduler owns layout
policy; the adapters only carry out pane and tab operations. The reasons for
that split are in
[`.agents/docs/decisions/shachar-multiplexer-backends.md`](../.agents/docs/decisions/shachar-multiplexer-backends.md).

### Backend selection

The `--multiplexer auto|zellij|herdr|herdr-core|tmux|headless` global option wins over
`[multiplexer] backend` in configuration (default `"auto"`). A value of `auto`,
from either place, falls through to the environment: `HC_TERMINAL_ID` present →
herdr-core, else `HERDR_ENV` present → herdr, else `ZELLIJ` present → zellij,
else `TMUX` present → tmux, else zellij. `headless` is never auto-detected. The
tmux and headless backends are described in
[Multiplexer backends: tmux and headless](./scheduler-multiplexer-tmux-headless.md). Environment variables count by presence, not value. The flag is validated when a command resolves the
backend, not at argument parse, so an unknown value fails only the command that
needs it. The configured `[multiplexer] backend`, by contrast, is checked when
the configuration loads. It is case- and space-insensitive and stored in
canonical form: `"HERDR"` loads as `herdr`, `" zellij "` as `zellij`, and an
empty value as `auto`. `shachar config` prints that canonical form.

`auto` follows `HERDR_ENV` unless `HC_TERMINAL_ID` is also present, so a
`shachar` started from a herdr pane drives that herdr server. `HC_TERMINAL_ID`
outranks it: a herdr server started inside an hc terminal hands that variable to
its panes, and `auto` then picks herdr-core, so pin the backend with
`--multiplexer herdr` there. The herdr-core backend is described in
[Multiplexer backends: herdr-core](./scheduler-multiplexer-herdr-core.md), which
also covers this precedence. To pin the backend, set `[multiplexer] backend` in your own
home-local layer (the `local_config` path `shachar config --paths` prints), or pass `--multiplexer`. The shared
`.agents/scheduler.toml` stays on `auto`, so checkouts are not pinned for one
operator's setup.

A `HERDR_SESSION` taken from the environment is validated the same way
`--session` is, and an invalid one fails the command with a config error that
names `HERDR_SESSION`. A session from `--session` or `[zellij] session` wins
over the environment (see [Session selection](#session-selection)): when one is
set, the environment value is neither used nor checked.

A conductor (`loop`, `serve`, `attach`) prints one stderr line at start naming
the backend it resolved, how it was chosen, and the session it drives (on
herdr-core, the hc terminal it runs in), for example `shachar: multiplexer herdr (auto: HERDR_ENV is set), session "fleet-1",
socket "/run/herdr.sock"`. The parenthesised source is `--multiplexer`,
`[multiplexer] backend`, or `auto` with the environment variable or default that
decided it; a `--multiplexer auto` or `[multiplexer] backend = "auto"` reports
that `auto` source, never `--multiplexer`. On herdr-core the line reads
`shachar: multiplexer herdr-core (auto: HC_TERMINAL_ID is set), terminal "t7"`:
the `auto` source is `env-herdr-core`, and there is no session or socket. On herdr the socket comes from
`HERDR_SOCKET_PATH`, and unset values print as `(herdr default)`. Environment
text is scrubbed of control characters and capped at 200 characters before it
is printed. `tick` prints no such line.

On herdr-core, `[multiplexer] panes_per_tab` and `[zellij] max_panes` bound the
worker tabs as they do on herdr: `panes_per_tab` is how many workers share one
`<base>-slaves-N` tab, and `max_panes` is the total worker cap. See
[Multiplexer backends: herdr-core](./scheduler-multiplexer-herdr-core.md).

## The herdr layout

herdr has workspaces, which hold tabs, which hold panes. Its ids are opaque
strings (`w1`, `w1:t2`, `w1:p3`), and the contract keeps them as strings.

- **The workspace is the home.** The home pane's workspace label is the
  home-tab base the fleet's worker tabs are named from, the same way the home
  tab's name is on zellij. A blank label, or one a registration cannot carry,
  does not refuse the `loop`: it registers under the default tab base
  (the repository root's directory name, else `Shachar`). The scheduler's attention markers decorate that **workspace label**, and
  every worker tab carries the fleet-wide marker set.
- **The home pane's session is checked before anything is stamped or typed.**
  `attach`, `compact`, `conduct loop`'s attached registration, a one-shot `tick`
  with no registrations (after a read-only snapshot) and `release`'s refocus
  target all check the home pane against the bound session. On herdr the check
  is snapshot membership against `HERDR_PANE_ID`, refused as `home pane "<id>"
  is not in this multiplexer session — run the scheduler from the pane it should
  live in`. The zellij check, including its refusal of a foreign
  `ZELLIJ_SESSION_NAME`, is described under
  [Zellij specifics](scheduler-configuration-zellij-2.md#zellij-specifics).
  `release` skips the refocus and still proceeds.
- **The registry records the home pane's zellij session.** `attach`, and a loop
  attached on zellij, write `home_pane_session` beside `home_pane_id`. A conductor
  bound to a different session serves that registration without its home pane:
  no reset, compaction or retitle, not counted as attached, the stamp left in
  place, one stderr note per foreign episode. The session is taken from
  `ZELLIJ_SESSION_NAME` only: with it unset the pane is stamped with no session,
  even when `--session` or `[zellij] session` names one, since only membership
  places the pane there. A record without the session (legacy, written with
  `ZELLIJ_SESSION_NAME` unset, or herdr) keeps the membership-only behaviour; a
  zellij conductor bound to a session still serves it with its home pane but
  says so, one stderr note per such episode. See
  [Conductor](scheduler-conductor.md).
- **Worker tabs are `<base>-slaves-N`.** Workers live in numbered sibling tabs
  in the home workspace (`Agentic-slaves-1`, `Agentic-slaves-2`, …), each
  holding at most `[multiplexer] panes_per_tab` workers (default `2`, at most
  `16`). New tabs take the smallest unused number, so a gap in the numbering
  is filled first.
- **The total cap is unchanged.** `[zellij] max_panes` is the total worker cap
  on both backends. `panes_per_tab` only decides how those workers are spread
  across tabs; it never adds to the total.
- **Backfill before creating.** A spawn goes to the first worker tab with a
  free slot. A new tab is created only when every existing worker tab is full,
  and only on a tick that actually spawns. An unclaimed root shell does not
  count toward `panes_per_tab`, because the next worker in that tab takes it.
- **A tab lives as long as its workers.** herdr closes a tab when its last
  pane closes, so worker tabs have **no console pane**. A worker tab disappears
  with its last worker and is created again when a worker needs it. (A
  workspace shachar creates for a headless serve keeps one console tab; see
  [Headless serve on herdr](#headless-serve-on-herdr).)
- **Worker panes are `exec`'d through the tab's shell.** The first worker in a
  tab takes the tab's root shell pane, and later workers split from the first
  pane in the tab. Each worker's command is sent with `pane run` as
  `exec <quoted argv>`, so the pane closes when the wrapper exits, like
  zellij's `--close-on-exit`. When the worker takes a root shell pane, the
  line starts with `cd <quoted cwd> &&`, because that shell may not be in the
  tab's directory. A worker cwd must be an absolute path; a relative one is
  refused before placement, so it creates no workspace or tab.
- **A failed pane launch may still have started its worker.** `pane run`
  acknowledges that herdr accepted the line, not that the command ran, so a
  failed launch may already have started its worker. The pane is closed on a
  best-effort basis. If that close succeeds, no worker is left running
  unsupervised, which is the safer failure. If the close also fails, the pane
  may stay open, and that close error is reported with the launch error. A
  launch error does not tell "never started" from "started, then killed".
- **An unused root shell is claimed after a restart.** shachar records each
  worker tab's unclaimed root shell in `<state_dir>/herdr-fresh.json`, under a
  lock, keyed by the herdr session (or by the socket when no session is bound).
  After a restart the next worker in that tab takes the shell only if herdr
  still lists it label-less in the same tab and workspace. Otherwise the record
  is dropped and the worker splits beside the tab's first pane. A record is
  claimable for 30 minutes after it was written (one minute of clock skew
  ahead is tolerated); an older one is dropped, and its shell is then left
  alone, never typed into or closed. herdr 0.9.5 exposes no server instance
  token (`status server` and `api snapshot` carry no pid, start time or
  instance id). Adoption proof uses the herdr socket's identity as a stand-in
  (see **Adoption needs proof** under
  [Headless serve on herdr](#headless-serve-on-herdr)), but a record is not
  bound to it, so it cannot be tied to the herdr server that created it. The
  lifetime bounds both a herdr restart that reuses pane ids and a root shell a
  person has started using. A label-less pane that shachar did
  not record is still never typed into or closed on a guess, because herdr
  does not say who opened a pane. The on-disk record is
  the claim even inside the process that created the tab: a one-shot `tick`
  takes no `loop.lock`, so it can share the state dir with a live loop, and
  whichever process removes the record first under that lock owns the shell.
  The other one splits, so a second launch line is never typed into a running
  worker.
  A new workspace's root shell is recorded too; the scheduler names it the
  console and never claims it, so its record is dropped (best effort, see
  below) if that pane is closed through shachar and otherwise expires. If the `pane list` that checks a
  record fails, the record is kept and that worker's launch fails; the next
  tick retries. If `herdr-fresh.json` cannot be read, shachar refuses to create
  a workspace or tab or to launch a worker rather than guess. When shachar
  closes a pane, any record of it is dropped, best effort: if
  `herdr-fresh.json` cannot be updated then, the record stays on disk, and it
  is still verified against `pane list` before any claim.
- **The launch line is quoted for POSIX shells and fish.** Every argv element
  is single-quoted, and a backslash is never left inside a quoted span, so
  POSIX `sh`-family shells and fish parse the line the same way. Any other
  login shell is unsupported for worker panes.
- **A control byte refuses the launch.** If the argv or cwd of a herdr worker
  launch contains a control byte (0x00–0x1F, 0x7F, U+0080–U+009F, or a raw
  undecodable 0x80–0x9F byte, the 8-bit form of a C1 control), the
  launch is refused before any tab or pane is created. Nothing is stripped,
  because argv is meaningful as written.
- **The pane label is the bead title.** A worker pane's herdr `label` is its
  title. The process's own terminal title (`terminal_title`) is never read,
  because an agent CLI prints bead ids into it.
- **Adoption is by label, in worker tabs only.** Orphan adoption reads pane
  labels only in the fleet's own `<base>-slaves-N` tabs. A labelled pane
  anywhere else in the workspace is never adopted. On a headless serve the
  workspace must also be one the board created (see
  [Headless serve on herdr](#headless-serve-on-herdr)).

A herdr fleet refuses to start from inside one of its own worker tabs, the same
way a zellij fleet refuses to start from its `-slaves` tab.

## Session selection

On herdr, shachar resolves the session exactly as on zellij: `--session`,
then `[zellij] session`, then the environment. The configured value is not
zellij-only. Whichever of the first two is set is passed to every herdr call
as `--session <name>` and so outranks `HERDR_SESSION`. Only when both are
empty does `HERDR_SESSION` choose the session, and when that is empty too no
`--session` is passed and herdr uses its default server. An operator who binds
`[zellij] session` for a headless zellij conductor and then runs on herdr
(including by `auto` detection) therefore addresses a herdr session of that
name. Leave it empty, or override it with `--session`, when the two backends
should use different sessions. `TestFleetZellijSessionFallbackAddressesHerdr`
in `internal/cli/fleet_test.go` pins this.

## Headless serve on herdr

`shachar serve` needs no herdr session. It looks for the workspace whose label
(with markers removed) matches the fleet's tab base (`--tab`, default the repository root's directory name, else `Shachar`). If herdr
cannot be reached, serve still starts, and the first snapshot error surfaces
from the tick. If several workspaces carry that label, it uses the one the
journal proves this board created (see below), or the lowest-positioned one
when none of them is proven, and reports the duplicate once per tick either
way. So an operator workspace that shares the label cannot shadow the fleet's. When no workspace
matches, the lookup creates nothing: the workspace is created on the first tick
that places a worker (and so a refused launch creates none).

**Adoption needs proof the board created the workspace.** A headless serve
places workers in the workspace it finds by label even without proof, but adopts an
orphan pane there only when the proof holds: the LATEST `_scheduler` journal
`note` from the scheduler actor for this label on this herdr endpoint AND this
herdr server instance names that workspace's id as its `workspace_id`, and no
later revocation clears it. The
endpoint is the herdr server the scheduler drives, resolved as in
[Session selection](#session-selection): `session:` plus the session name when
one resolves (`--session`, else `[zellij] session`, else `HERDR_SESSION`),
otherwise the socket path (`socket:` plus `HERDR_SOCKET_PATH`, or herdr's
default socket when that is unset). Changing the session, including
`[zellij] session`, changes the endpoint, so proofs journalled under the old
endpoint no longer count.

The server instance is measured around each tick's snapshot, and again around
the creation of the workspace, as the identity (device, inode, change time) of
the socket `herdr status server --json` reports; the creation note records the
instance measured around the creation. herdr 0.9.5 gives the socket a new inode
and change time on every server start, and exposes no other instance identity
(measured in an isolated probe session). A restart under the same endpoint
therefore changes the instance, and proofs journalled under the old server stop
counting, with no revocation note. The second measurement of each pair always
runs the status command, so it checks that the server is running and re-reads
the socket path. The first may instead stat a path an earlier measurement read,
without asking herdr again; a path is reused at most once. So a pair usually
runs the status command once. A pair whose snapshot or creation fails makes no
second measurement; if its first measurement reused a cached path, the next
pair runs the status command twice. One stat does not show the server is live
(a killed server leaves its socket behind), so proof binds only to two equal
measurements around a snapshot or creation that reached the server. If the
instance cannot be measured (for example the status command fails, the server
reports not running, or the socket cannot be stat'ed) or it changes during the
snapshot, adoption fails closed; when the label lookup finds a workspace (not
when the fleet uses its home pane's own workspace) the tick reports `could not
identify the herdr server instance to check who created workspace "<label>" (id
<id>): <cause>`. Placement is unaffected. If it cannot be measured around the
creation, the workspace is still created and used but its note proves nothing,
and the tick reports `could not identify the herdr server instance that created
workspace "<label>" (id <id>), ...`; close the workspace and the next placement
re-creates and proves it.

The note
`ensureGroup` writes on `created workspace "<label>" (id <id>)` records
`workspace_id`, `workspace_label`, `herdr_endpoint` and `herdr_instance`; only
notes whose label, endpoint and instance all equal this scheduler's current
ones count, and the latest wins. herdr
ids restart per server and session, so when a tick sees the proven id gone, or
present under a label that no longer matches (markers, case and surrounding
space ignored, the same rule the lookup uses), it journals a revocation note
(`revoked_workspace_id`, with the label, endpoint and instance, so it clears
only the proof of the same instance) and the id must be proven afresh by a new
creation note. Notes written before the label, endpoint or instance keys
existed prove nothing, so a workspace created before upgrading is never adopted
from until it is re-created (close it; the next placement re-creates and proves
it). Without
proof each would-be adoption is refused and reported in the tick errors as
`<bead>: pane <pane> is in workspace "<label>" (id <id>), which no scheduler on
this board created; not adopted`. That refusal is reported once per scheduler
process for each pane in each workspace, not on every tick; it is remembered
only once a tick that reports it succeeds, so a failed tick's refusals are
reported again next tick. The pane is still not adopted. A one-shot `conduct
tick` is its own process, so it reports the refusal, and exits 1, each time it
runs. If the journal cannot be read, adoption fails closed and the read error is
reported. Proof itself is read from the journal each tick, not held in memory
(only which refusals were already reported is remembered, per process), so a
workspace this serve created is adoptable from the next tick on, across
scheduler restarts. If the proof note cannot be journalled right after the
workspace is created, the scheduler closes the workspace again so the next tick
recreates and journals it; if closing also fails, the tick error says to close
it by hand. Either way the bead that tick was placing is released (its run
journals `run.released` and the bead goes back to `open`) before the tick
error is returned, so the next tick places it again rather than leaving it
claimed with no pane. The same holds for any start failure that fails the tick
after the claim. An operator's workspace that merely carries
the label is never adopted from, so its `<base>-slaves-N` panes cannot become
phantom runs. The home-pane path (scheduler started inside the workspace) is
trusted unchanged. Known limitations: (a) a worker placed in an unproven,
operator-labelled workspace cannot be re-adopted after a restart; (b) after a
herdr server restart the restored fleet workspace (same id, same label) is
unproven under the new server and stays so; workers placed in it afterwards
behave as in (a). This is deliberate: a restart ends every pane's process, so a
restored pane titled with a bead id is not that run. Close the restored
workspace to have the next placement re-create and prove it; (c) renaming the
fleet workspace (beyond markers, case and space) revokes its proof; once the
revocation is journalled it stays revoked even if the workspace is renamed
back (close it and the next placement re-creates and re-proves it), and if the
revocation cannot be journalled the error is reported and the write is retried
next tick; (d) one server reached by two endpoint spellings (session vs socket,
or two spellings of one socket path) keeps separate proofs; (e) anything that
changes the socket's change time without a restart (chmod or chown of the
socket) also drops the proof. (b), (c), (d) and (e) all fail closed (no
adoption), never open.

**Limitation.** The socket identity stands in for the server instance only
because herdr 0.9.5 recreates its socket on every start. A herdr version or a
supervisor that keeps the socket across restarts (socket activation, for
example) would make a restart look like the same instance, so the old server's
proofs would keep counting. Proof is not gated on herdr's version: `herdr status
server --json` reports one, but a version cannot show how a supervisor handles
the socket, and an allow-list would stop adoption on every herdr upgrade. A real
instance token, once herdr exposes one, should replace the socket identity.

The serve's start line (see [Backend selection](#backend-selection)) names the
herdr session and socket it reached, so the operator can see which server a
headless serve is driving.

herdr creates a workspace with one root tab holding a shell. shachar names
that tab, and its pane, `scheduler console`, and leaves it there: it is never a
worker tab, it is never typed into, and it is not counted toward
`[zellij] max_panes`. It plays the part of the console pane in a zellij
`-slaves` tab. herdr closes a workspace when its last pane closes, so without
the console the workspace, with its label and attention markers, would go
away with its last worker and be created again on the next spawn. Closing the
console by hand is safe; the workspace then lasts only as long as its workers.
If the rename fails, the tick reports the error and still places the worker.

## What is unchanged on zellij

On zellij nothing changes. There is still one `<home tab>-slaves` tab for the fleet,
kept alive by its console pane, with integer tab ids, the same journal bytes,
and the same command lines. `[multiplexer] panes_per_tab` is ignored there.

## Sessions

`--session` names the herdr session a call targets. Without it, shachar uses
`[zellij] session`, and only when that is empty too does it read
`HERDR_SESSION` and pass that as `--session` (see
[Session selection](#session-selection)). Measured on herdr 0.9.5,
`--session A` reaches A even when an inherited `HERDR_SOCKET_PATH` names another
session's socket or a path that does not exist, and without `--session` the
socket path decides. So shachar passes the environment to herdr unchanged, with
no scrub. Pane ids are not unique across sessions (two fresh sessions each had
`w1:p1`), so the membership check `attach` and `compact` make against the bound session's
snapshot is necessary but cannot by itself prove that the pane is yours.

A pane of a named session inherits `HERDR_SESSION=<name>`; a pane of the
default session inherits no `HERDR_SESSION` (measured on herdr 0.9.5 in an
isolated probe session). The release and reap tie check (`internal/terminate`)
relies on that: it signals a recorded wrapper pid only when the pid's
`HERDR_PANE_ID` names the pane AND its `HERDR_SESSION` equals the session the
client is bound to. A client that resolved no session addresses the default
session and so matches only a pid with no `HERDR_SESSION`. A pid in another
session whose pane id matches is therefore not tied: its pane is closed
directly and the pid is never signalled. `herdr session list` names the
default session `default`; whether `--session default` addresses it was not
measured. If it does, a client bound that way fails closed in the same way,
because the default session's panes carry no `HERDR_SESSION` to match it.

## Probing herdr safely

Never run `herdr` against the inherited session, the one named by the
`HERDR_*` variables of the pane you are in, which is the operator's live
workspace. For a live check, unset `HERDR_*` and start an isolated server with
`herdr --session shachar-probe-<pid> server`. When you are done, run
`server stop` and then `session delete` against that same session name.
`herdr status server --json` reports the socket path even when the server is
down. For a manual check, run it only against an isolated `--session` probe;
the scheduler's own calls are the only live use. Unit tests never need
a live herdr: they use `multiplexer.Fake` or a recording runner.
