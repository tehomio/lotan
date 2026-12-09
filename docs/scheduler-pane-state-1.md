# Scheduler: Pane State (part 1)

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler.md) · [Overview](./scheduler.md) · [Next →](./scheduler-pane-state-2.md)

## Pane and tab titles

The pane title is the whole UI, so it carries six facts at once — four
attention markers, the task, and the pull request:

```
[EXHAUSTED] [BLOCKED] [NEEDS INPUT] [STALLED] tevel-a1 · Add rate limiting · PR#531 ⇦ ready
```

| segment          | means                                                |
| ---------------- | ---------------------------------------------------- |
| `[EXHAUSTED]`    | it gave up — a bounded loop ran out of rounds        |
| `[BLOCKED]`      | another bead has to land first                       |
| `[NEEDS INPUT]`  | a human is waiting to be asked                       |
| `[STALLED]`      | its screen stopped moving and its journal went quiet |
| `tevel-a1 · …`   | the bead id and the task                             |
| `PR#531 ⇦ ready` | the pull request and its state                       |

The PR segment appears as soon as a pull request exists, and gains the `⇦`
marker when the PR is genuinely waiting on a person — open, not a draft, and
either green or carrying a changes-requested review. A PR whose CI is still
running is waiting on a machine, and is not marked.

All four markers — `[EXHAUSTED]`, `[BLOCKED]`, `[NEEDS INPUT]` and
`[STALLED]` — are stamped on the pane **and on both tab names** (home and
`-slaves`), so a pane that has stopped is visible from the tab bar regardless
of which tab is in front. The exception is the block and exhaustion markers on
the pane: a blocked or exhausted run's pane is culled on the same tick or the
next (see [blocked runs](scheduler-input-failures-1.md#blocked-runs)), so its
`[BLOCKED]` or `[EXHAUSTED]` lasts on the pane only until that cull, and a refused
cull (the home pane, or a pane outside this fleet's worker tabs) keeps the marker on
it. On the tab names it stays for as long as any parked run exists.

A run can carry more than one at once — they are different facts, and none
implies another — and they lead in the order shown,
by how little will resolve them without a person: an exhausted run is waiting
on nothing at all, a blocked one on another bead, and one needing input on
whoever reads the marker. `[STALLED]` goes last of the four despite naming a
condition that rarely ends on its own: the other three report what somebody —
the pane's own agent, or `bd` — told the scheduler, while `[STALLED]` is what
the scheduler worked out on its own with nobody reporting anything (see
[Stalled panes](scheduler-input-failures-2.md#stalled-panes)), so it yields to any marker that carries a
reason. Decoration is idempotent and every known marker is stripped before
re-rendering, so markers never compound and a stale one never survives a state
change.

Panes and tabs belong to the one fleet: the home tab's name is only the base its
`-slaves` tab is named from, and no tab name decides which runs it owns.

The bead id is never truncated — pane titles are *parsed* to recover a run after
a scheduler restart, and truncation eats the human-readable task text first.

## State, and why recovery is free

All durable state is an append-only JSONL journal per run, joined now by two
kinds of file the [conductor](scheduler-conductor.md#one-conductor-one-fleet) owns:

```
<state_dir>/                        # `effective_state_dir` of `shachar config --paths`
                                  #   (the home-local layer, where the worker command
                                  #   lives, is a separate file: `local_config`)
  loop.lock                       # the election's flock; carries the holder's
                                  #   pid, informational only, never read for
                                  #   liveness
  focus.lock                      # empty flock serializing `drain add`
                                  #   admission; never read, never a run
  herdr-fresh.json                # herdr root panes awaiting their first worker
  herdr-fresh.lock                # empty flock serializing herdr-fresh.json
  fleets/<name>.json              # the fleet's registration: tab_base,
                                  #   home_pane_id, source, timestamps, optional max_priority
  fleets/<name>/reports.jsonl     # the fleet's tick reports, appended by
                                  #   the conductor and tailed by followers;
                                  #   rotated to reports.jsonl.1 past 5 MiB
  runs/<bead-id>/journal.jsonl    # every fact about the run, in order
  runs/_scheduler/journal.jsonl   # scheduler-level questions, notes, and the
                                  #   molecule ignore list — never archived
  archive/<bead-id>-<ts>/         # finished runs: journal + summary.json
```

Neither new kind is a journal. A registration file is a small, atomically
overwritten JSON document with no history — its whole point is to answer "what
does the registry say *right now*," so `os.replace` and no lock is enough.
`reports.jsonl` is append-only like a run's journal, but it holds *rendered*
tick output for a follower to reprint, not facts a fold replays — a torn or
unreadable line is skipped exactly as a torn journal line is, and losing one
costs a follower one printed report, never the fleet's own state. Losing
`loop.lock` or a registration file is always recoverable: the next `loop` /
`serve` / `attach` invocation re-registers the fleet, and a missing lock file is
simply created on the next `flock`. The same holds for `focus.lock`, which is
empty and is recreated by the next `drain add`; the only cost of deleting it
mid-admission is that one concurrent `drain add` is not serialized against the
holder.

`herdr-fresh.json` is a small, atomically replaced record of herdr root panes
awaiting their first worker. Each record carries its creation time and is
ignored once it is 30 minutes old. Losing it, or a record expiring, costs at
most one idle shell per affected tab (the pre-fix behaviour), never a worker. A
non-regular file at its path (a FIFO, a directory, a symlink) is refused rather
than opened, and a `herdr-fresh.lock` held for more than 10 seconds fails the
call instead of waiting, so neither can hang a tick.

The scheduler's board state is not cached: it is recomputed by replaying
journals every time, so a scheduler killed mid-tick and restarted knows exactly
what its predecessor knew about the board, because it never knew anything the
journals did not (the herdr root-pane record is an exception, and it holds no
board state). The conductor is the exception: it carries a kept set across
ticks, in memory. The fleet's kept run ids from its last successful tick are
read by the next rotation when it picks force-cap retirements (see
[Which panes go first](scheduler-usage-throttle.md#which-panes-go-first)). That
set is not journaled, so a restarted loop starts without it.

Both the scheduler and the worker append to the same file, so appends take an
exclusive `flock` and always seek to the end under it. Reads are forgiving — a
line torn by a killed writer is skipped, costing one event rather than the run.

**Both readers in that module must step over the same shapes**, and that is an
invariant rather than a nicety. The append path re-reads the whole file to pick
the next `seq`, so a line only the *reader* tolerates is one that kills every
subsequent append while reads carry on working: the journal stops growing and
nothing says why, which from the outside looks like a healthy fleet with an
idle drain list. That has now bitten in both directions — once with the reader
too strict (#585), once with the append path too strict — so `internal/journal`
states the rule where whoever widens one will meet it: *if you widen one, widen
the other*.

**The rule covers where a line ends, not only which lines are unreadable.** The
two readers split the file independently, so a change to how one of them finds
a line boundary is a change to which lines the other has already counted. That
bit too, and quickly: the fix for the torn-tail case opened the journal in
binary, which splits on `\n` alone where text mode splits on `\r`, `\n` and
`\r\n` — so a journal carrying a bare `\r` was replayed short while the append
path went on counting every line. Two events out of four vanished from the
replay with the sequence unaffected and nothing raising, which is the quietest
failure this file has produced yet.

Events are `<subject>.<past-tense-fact>`: `run.claimed`, `run.attributed`,
`run.worktree_ready`, `run.spawned`, `run.adopted`, `run.lost`, `run.revived`,
`run.pr_state`, `run.bead_closed`, `run.reaped`, `run.archived`,
`run.released`, `run.blocked`, `run.unblocked`, `run.exhausted`, `run.resumed`,
`run.parked`, `run.park_labeled`, `run.unparked`,
`run.human_alerted`, `run.blocker_commented`,
`run.stalled`, `run.unstalled`, `run.memory_wedged`, `run.memory_recovered`,
`run.respawned` (a persona spawn over its budget re-spawned once, by the pane or the
scheduler backstop), `run.summary` (one terminal record for each Build run),
`run.record` (the compact header of a finished run's record: workflow, lane,
outcome, the wall-time classes, fingerprint and `file`, never token rows or finding
text), `run.review_findings` (count-only: `counts` for `build:must-fix`,
`build:should-fix` and `build:nit`, and `rounds`),
`run.handoff_stuck`, `run.handoff_unstuck`,
`run.briefed`, `run.rebased`, `run.rebase_conflicted`, `worker.started`,
`worker.phase`, `worker.pr`, `worker.limits`,
`worker.completed`, `worker.finished`, `worker.failed`,
`molecule.poured`,
`molecule.forgotten`, `focus.set`, `focus.bead_allowed`, `focus.cleared` (the
drain list's events; see [Drains](scheduler-drains.md)),
`scheduler.started`, `scheduler.reloaded`,
`scheduler.reload_refused`, `scheduler.tick_failed`,
`scheduler.tick_recovered`, `scheduler.compacted`, `scheduler.prompts_seen`,
`fleet.limits`,
`worktrees.fetched`, `input.requested`, `input.answered`,
`bead.attempt_failed`, `bead.attempts_cleared`. Add events; never repurpose
one, or old journals start meaning something new — `run.attributed` is
additive for exactly this reason: naming an owner is a different fact from
`run.adopted` marrying a pane to a run, so it got its own event rather than
reusing that one.

Optional keys, all absent on journals written before they existed (the fold
ignores them, and `journalotel` exports any key not on the journal data
allowlist as a size, so `asset_hashes` never exports as a value):

- `run.spawned` and `run.revived`: `shachar_version` (the scheduler binary's
  build version) and `asset_hashes` (payload-relative path to its 64-hex
  sha256, such as `.shachar/personas/architect.md`).
- `run.pr_state`, beside `number`, `url`, `state`, `ci`, `head_sha`,
  `review_decision` and `is_draft`: `first_head_sha`, `first_push_ci` (the `ci`
  value set, only when proven), `foreign_commits` and `changes_requested`
  (integer counts, never a boolean) and `merge_sha` (only once merged). The
  `state` values stay `open`, `merged`, `closed`. The scheduler writes them
  from the one `gh pr list`/`gh pr view` call each poll already makes
  (`createdAt`, `author`, `commits`, `reviews` and `mergeCommit` join the
  requested fields): `foreign_commits` and `changes_requested` are always
  present; `first_head_sha`, `first_push_ci` and `merge_sha` only when
  non-empty. `first_head_sha` is set only on the poll that first sees the pull
  request, and only when it was created within one `poll_interval_seconds` of
  that poll and carries exactly one commit; otherwise it stays absent for the
  life of the pull request. `first_push_ci` is set once, when the head is still
  `first_head_sha` and CI is `success` or `failure`. `foreign_commits` counts
  commits with no author login equal to the pull request author's (a commit
  whose authors carry no login is not counted); `changes_requested` counts
  `CHANGES_REQUESTED` reviews; `merge_sha` is `mergeCommit.oid`, never the head.
  `createdAt` and the commit count are read each poll but never journaled.
- `worker.usage` carries the usage file's keys verbatim, so the optional
  `harness` `{name, version}`, the `steps` rows and each `subagents[]` entry's
  `provider`, `model`, `effort`, token fields and `complete` appear exactly as
  the harness wrote them; an absent field stays absent.

`run.parked` may carry `human_gate` `{kind, action, blockers}`, `kind` being one
of `needs-spec`, `excluded-label`, `outside-focus`, `exhausted`, `unnamed-block`,
`strand`. Both new events are scheduler-written and carry the episode's
`parked_at`; the fold ignores a record whose `parked_at` is not the current
episode's and resets both on `run.unparked` or a `run.parked` with a new
`parked_at`. A `run.parked` without `human_gate` folds as not human-gated.

`fleet.limits` is `worker.limits`'s counterpart one level up, carrying the same
applied/dropped/unknown trichotomy on the never-archived `_scheduler` run. A
[conductor](scheduler-conductor.md#one-conductor-one-fleet) journals it only when
a fleet memory slice is configured, and that configuration is retired, so a
current conductor writes none; journals written earlier keep theirs.
`scheduler.tick_failed`, `tick_recovered`, `compacted`, and `prompts_seen` carry
a `"domain"` payload key an earlier release used to tell fleets apart. The one
fleet writes it empty, and a record with no `domain` key folds the same way, so a
journal written by any release replays byte-identically.

`bead.` is a new subject, distinct from every `run.` event above it: those are
all facts about *one run*, recorded on that run's own journal, which
[a release archives](scheduler-safety-resources-1.md#dead-workers). `bead.attempt_failed` and
`bead.attempts_cleared` are facts about a **bead across every run of it** —
the whole point of [the dead-worker circuit breaker](scheduler-safety-resources-1.md#dead-workers) — so they
live on the shared, never-archived `_scheduler` journal instead, the same home
`molecule.poured` uses for the same reason.

## Adopt and revive

Panes outlive the process that created them, so re-marrying the two is a normal
flow rather than an error path. Each tick:

- a run whose pane has vanished, or sits outside this fleet's worker tabs
  (every pane does, while the fleet has none) and whose worker has reported
  exiting, is marked **lost**, and —
  unless `--no-revive` — respawned into a fresh pane, reusing its existing
  worktree and branch. It is never re-claimed or restarted at zero. A run that
  is [blocked](scheduler-input-failures-1.md#blocked-runs) or [exhausted](scheduler-input-failures-1.md#exhausted-runs) is not respawned while the state
  stands: it is **parked** instead, holding no slot from the tick after its pane is culled (a refused cull keeps the slot). Parking (`run.parked`,
  and `run.unparked` when the parking episode ends: resume in a pane, `shachar release` without `--keep-bead`, or a scheduler-side archive) culls a blocked or
  exhausted run's pane and flags its bead, so a parked run is never held in a
  pane. While the fleet has worker tabs, a pane dragged out of them — into a
  worker-named tab that is not one of the fleet's, or into a tab that is no
  worker tab — is not marked lost while its
  worker has not reported exiting: each tick reports it as an error until it
  is moved back, its pane is closed, or its worker exits, so no second agent is
  started on the bead. While it sits there it is not judged for a
  [stall](scheduler-input-failures-2.md#stalled-panes). While kept, the
  scheduler types nothing into it (no brief, no handoff request, and none is
  recorded as pending), and its checkout is not rebased. While the fleet has no
  worker tabs, a pane in a tab that is not worker-named is in place while its
  worker has not reported exiting: it is briefed, rebased and told, and asked
  for handoffs like any other. Once its worker reports exiting, the run is
  marked lost like any pane outside the worker tabs, and nothing is typed into
  the pane, which may have fallen back to a shell.
  A pane in a worker-named tab that is not one of this fleet's — a leftover
  from another tab base, or a duplicate of its own name — is kept the same way,
  also when the fleet has no worker tab left.
- a pane in the fleet's `-slaves` tab (on herdr, any `<base>-slaves-N` tab) that no live run owns is **adopted** by reading
  the bead id out of its title. If no journal exists for that bead at all, one
  is created, so a pane a human started by hand in a worker tab the fleet owns
  joins the board. On a headless herdr serve, the workspace holding that worker
  tab must also be proven by the board's latest creation note for its label,
  on the same herdr endpoint and server instance, not since revoked
  ([herdr](scheduler-multiplexer-herdr.md#headless-serve-on-herdr)); an orphan
  in an unproven workspace is refused and reported, never adopted. A title naming
  a **molecule** step — declared or merely molecule-shaped — is skipped: that
  pane belongs to a workflow run, not to the scheduler (see
  [Selection](scheduler-lifecycle-selection.md#selection-the-drain-list-then-veto)).

Manual equivalents: `shachar adopt --pane terminal_12`,
`shachar release --run <bead> --reason "…"`, `shachar status`.

`shachar adopt --pane P [--run BEAD]` journals `run.adopted` (source `manual`)
for the run. The repository's one fleet owns every run, so adopt names no owner
and re-homes nothing. A pane adopted from outside the fleet's worker tabs is kept
and reported each tick until its worker exits, then lost and revived as usual.

On zellij, the `-slaves` tab keeps a plain shell **console** pane for its whole life.
Zellij deletes a tab when its last pane closes, so without it the tab would
evaporate every time the final worker was reaped and be recreated on the next
spawn, churning tab ids and losing its place in the tab bar. The console pane
carries no bead id, so it is never adopted as a run.

On herdr there is **no console pane**. A worker tab is removed together with
its last worker and created again when a worker needs it, so reconcile treats
a tab's absence as normal and reads it from a fresh snapshot, never from the
result of the close. See
[Multiplexer backends: herdr](scheduler-multiplexer-herdr.md).
The same holds on herdr-core, where a worker tab exists only through its
terminals' `herdr.tab` label and vanishes with its last terminal. See
[Multiplexer backends: herdr-core](scheduler-multiplexer-herdr-core.md).


