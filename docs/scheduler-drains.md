# Drains

In drains mode the drain list is the only source of work for the fleet, apart
from a pending dashboard Research request, which a human requested for that one
bead. Nothing enters the list automatically, except an accepted Research epic
(see [Research auto-drain](#research-auto-drain)); an operator adds every other
epic or bead with [`lotan drain add`](#lotan-drain-add).

This page is the operator reference for the drain list. The scheduler overview
is [`scheduler.md`](./scheduler.md); a pause is described in
[`scheduler-pause.md`](./scheduler-pause.md).

## Turning drains mode on

Set `mode = "drains"` under `[selection]` in the scheduler configuration:

```toml
[selection]
mode = "drains"
```

Any configuration layer may set the key, under the ordinary layer precedence:
`~/.lotan/overlay/config.toml`, `~/.lotan/config.toml`, the optional committed
`.agents/lotan.toml` (or legacy `.agents/scheduler.toml`),
`~/.lotan/overlay/repos/<key>/config.toml`, the machine-local
`~/.lotan/repos/<hash>/config.toml`, the file named by `$LOTAN_CONFIG` (legacy
`$TEVEL_SCHEDULER_CONFIG`) and the `--config` file. The value is trimmed and
matched case-insensitively; a value the loader does not recognise is a
configuration error naming `[selection] mode`. `lotan config --paths` prints, as
JSON, the repository root, `repo_key`, `owner_repo_key`, resolved `scope`,
`core_root`, `formulas_dir`, `rendered_root`, `user_layer_dir`,
`repo_layer_dir`, the machine-local config path, the state-directory and
usage-file paths and whether a configuration migration is pending; it reads no
config value.

In drains mode the repository has exactly one fleet. It owns every run on the
board and stamps no domain. The keys that used to configure several fleets are
retired: `[selection] include_labels`, `domain`, `domain_dimension` and
`require_domain`, every `[[fleets]]` table and `[fleet]`. Loading accepts them
in any layer, ignores them, and is never refused because one is present or
because two of them disagree. This holds when a different layer sets the mode
than the one that carries the retired key.

Each retired key present prints one warning to stderr, naming the layer file and
the key (never its value):

```text
<layer path>: warning: <key> is retired by [selection] mode = "drains" and ignored
```

`<key>` is the dotted key: `selection.include_labels`, `selection.domain`,
`selection.domain_dimension`, `selection.require_domain`, `fleets` or `fleet`.
A key set in several layers warns once, naming the first layer that sets it.
Remove the key from the layer to silence the warning.

## What the fleet works

A bead is admitted only when it is a drain entry or a descendant of an epic
drain. Every other ready bead is rejected as not in any drain; with an empty
drain list the rejection reads `not in any drain (the drain list is empty)` and
the fleet spawns nothing. A pending dashboard Research request is the one
exception: it is admitted ahead of drain selection for the one bead a human
named, whether or not that bead is in a drain.

Labels:

- `auto` is inert: it is neither required nor honoured.
- `no-auto` keeps excluding a bead under an epic drain until an operator
  releases it by name with [`lotan drain allow`](#lotan-drain-allow). The
  allowance ends with the drain.
- `domain:*` labels are data labels. They have no effect on admission.

A drain member is still withheld when it is an epic (a container, never worked
itself), a molecule step, labelled `needs-spec`, closed or blocked, already holds
a run, or waits on a prose prerequisite or an open blocker in `bd`. The
`[guardrails]` limits (`never_unattended`, `max_spawns_per_tick`,
`require_worktree`) apply to every spawn. Naming a drain is the operator's
override of the ordinary label policy, so `[selection] exclude_labels` is not
consulted for a drain member; `no-auto` is the one hold a drain does not waive.

## Ordering

Each entry's own `bd` priority is read fresh on every tick, so lowering an
epic's priority takes effect on the next tick. An entry whose bead reports no
priority ranks last. Ordering is strict and work-conserving:

- A lower-priority entry gets a slot only when every higher-priority entry has
  no workable candidate that tick. A candidate withheld for consent is not
  workable, so its entry does not hold the slots back.
- Entries of equal priority split the fleet fairly: picks alternate between
  them, starting with the entry holding the fewest active runs, and ties keep
  list order.

Worked example. The list holds epic A (P1), epic B (P2) and epic C (P2). A has
two workable beads. B already has one active run and two workable beads. C has no
active runs and two workable beads. Four slots are free:

| Slot | Goes to | Why                                                            |
| ---- | ------- | -------------------------------------------------------------- |
| 1    | A       | P1 outranks P2 while A has a workable candidate                |
| 2    | A       | still the only P1 entry with a candidate                       |
| 3    | C       | A is exhausted; B and C tie at P2 and C has the fewest runs    |
| 4    | B       | the P2 pair alternates, so B follows C                         |

If A's remaining beads were all held for consent, the next tick would give every
free slot to B and C instead of idling: C first, because it then holds fewer
runs than B.

A member bead's own priority orders it only within its drain; it never lifts
the drain past another one. A P0 bead under a P2 epic waits while a P1 drain
has workable beads. There is no command that moves a drain: to reorder
drains, change the drain bead's own priority with
`bd update <drain> --priority N`; the next tick uses it. The Hub's dispatcher
uses the same ordering for hub drains, and it leases a finished epic's pending
acceptance run before any drained bead (see
[Hub bead dispatch](./scheduler-web.md#hub-bead-dispatch-worker-mode)).

## Epic drains and one-bead drains

An **epic drain** works the unfinished beads beneath an epic, at any depth. It
takes an optional `--max-priority N` ceiling (an integer 0 to 4): the drain then
works only beads at or above PN, plus every unfinished bead blocking them,
wherever it sits. `--note` records why. An epic drain ends when its epic is
closed or nothing unfinished remains beneath it.

A **one-bead drain** is a non-epic bead the operator names. It is ranked by the
bead's own priority, takes no ceiling, and ends when the bead closes or no
longer exists. Naming it is its consent: it waives `no-auto` for that bead only.
Adding a non-epic bead that is, or sits beneath, an active epic drain is
refused, and so is adding a closed or blocked bead.

Drain entries are journal events, so the list survives restarts. An epic drain
is a `focus.set` event; a one-bead drain is the same event carrying
`drain_kind = "bead"`; ending either is a `focus.cleared` event naming its id. A
journal written by any release of this change folds on any other, and a
`focus.set` written before one-bead drains existed folds as an epic drain with
its ceiling and allowances unchanged.

## Epic integration branches

An epic drain's children land on one integration branch, `epic/<id>` (named by
`[worktree] epic_branch_template`, default `epic/{id}`, where `{id}` is the epic's
bead id and `{slug}` its slug; a template rendering an unsafe git branch name is
refused), instead of on the base ref. A one-bead drain and an unfocused run do not: they branch
from and target `[worktree] base_ref`.

For each child an epic drain admits, the scheduler:

- ensures `epic/<id>` exists on the remote of `[worktree] base_ref`, pushing
  that base ref as the new branch when it is absent. A concurrent create that
  loses the race counts as success once the branch is visible on the remote;
- cuts the child's worktree off `<remote>/epic/<id>` and journals that base
  and the target branch on `run.worktree_ready` (`base_ref`,
  `target_branch`);
- starts `lotan worker` with `--target-branch epic/<id>`, so the pane's
  environment carries `LOTAN_PR_BASE_BRANCH=epic/<id>`. The same target is
  passed again on every revive.

`LOTAN_PR_BASE_BRANCH` is the branch a pane's pull request targets. The
Pull-request skill and the Build formulas read it as
`${LOTAN_PR_BASE_BRANCH:-main}` for the worktree base, the rebase target and
`gh pr create --base`, so a child's pull request lands on `epic/<id>`. Absent
the variable, a pane targets `main`. Checkout refresh rebases each worker onto
the base its `run.worktree_ready` recorded, so an epic child moves with
`origin/epic/<id>` and not `origin/main`; see
[`scheduler-checkout-refresh.md`](./scheduler-checkout-refresh.md).

### Post-merge children

Some work under an epic can only run once `epic/<id>` is on the default
branch: a new default-branch CI workflow, an `@refs/heads/main` OIDC rule, a
Flux/Argo `main` sync, or a digest pin of an artifact `main` builds. Label such
a child (or a sub-epic holding it) `post-merge` (or `phase:post-merge`,
case-insensitive). An epic's **post-merge set** is every unfinished bead in its
subtree that carries the label, every unfinished descendant of a labelled
sub-epic, and, to a fixed point, every unfinished bead in the subtree blocked
(`blocks`) by a bead already in the set, read from both the `bd list` and the
`bd show` dependency shapes. This is the epic's **blocking** post-merge set.

A bead labelled `post-merge-chore` (or `phase:post-merge-chore`,
case-insensitive) is a non-blocking **post-merge chore**, for example a diagram
sync. Its closed set (descendants and `blocks` dependents, minus the blocking
set) is the epic's post-merge chore set. Chores are withheld exactly like the
blocking set until the epic integrates, but once only chores remain unfinished
the epic is classed closable (`selection.PostMergeFinishedEpics`), whereas a
blocking post-merge bead still holds it open in stage `post-merge`. A bead
carrying both labels is blocking. The drain report's `post-merge:` line lists
chores along with the blocking set.

The epic's drain withholds its post-merge set (blocking and chore) with the
reason `waiting for epic integration merge before post-merge work` until the epic's closeout reaches the
durable stage `post-merge`. The withheld beads do not hold back integration:
once every other bead in the subtree is closed (an unlabelled sub-epic left
with only post-merge descendants counts as done, though it stays open), the
close gate below runs for the epic. After the integration pull request merges,
the release is confirmed and the OpenSpec guard passes (or at once when no
`epic/<id>` exists on the remote), the closeout moves to stage `post-merge`
instead of closing the epic. It keeps the pull request number and URL, the
merge commit, the release mode and tag, and its detail reads `integration
landed; N post-merge bead(s) remaining`. The epic and its drain stay open.

From then on, every remaining or newly filed child of the epic branches from
and targets `[worktree] base_ref` instead of `epic/<id>`, and no integration
branch is created again. The standalone scheduler cuts the worktree off
`[worktree] base_ref` and the pane's `LOTAN_PR_BASE_BRANCH` names the default
branch. The Hub leases the bead with `target_branch` set to the repository's
default branch (`main` when unset), keeping `drain_epic`. The gate never opens
a second integration pull request from a `post-merge` closeout, even when the
squash-merged `epic/<id>` was not deleted on the remote. When the last child
closes, the epic closes with the saved pull request, merge commit and release
tag on `epic.closed`, its closeout is cleared (reason `closed`) and the drain
ends.

### Closing a finished epic

Every epic close, in a drain or from the backlog, passes a closeout gate. Once
an epic's children are all closed, the scheduler asks the remote for
`epic/<id>` and reads the epic's closeout state from the `_scheduler` journal:

- no `epic/<id>` on the remote and no closeout in flight: nothing holds the
  epic, it closes as usual, and GitHub is never asked;
- an open integration pull request: the epic stays open (stage `pr-open`, with
  the pull request's CI), and an `epic-integration` action names it;
- `epic/<id>` ahead of the base ref with no pull request, or advanced past an
  older merged one (its tip is not the merged head): the scheduler opens one
  from `epic/<id>` into the default branch and holds the epic. The title is
  `<type>(<slug>): <epic title>`, where `<type>` is the highest-precedence
  Conventional Commit type among the branch's commits
  (`feat > fix > hotfix > perf > refactor > build > ci > test > docs > chore`,
  `feat` when none is recognized), with `!` after the scope when any commit is
  breaking;
- a closeout already at stage `post-merge`: it passes at once with the facts
  it saved, and the remote and the forge are not asked (see
  [Post-merge children](#post-merge-children));
- a pull request closed without merging while work is still ahead: stage
  `release-failed` naming it. No duplicate pull request is opened;
- a merged pull request (its head is the branch tip, or nothing is ahead, or
  the branch was deleted on merge): the release is confirmed next, under the
  resolved lifecycle `[release]` mode (`release:<token>` labels narrow it).

Release confirmation by mode:

- `none`: confirmed at once.
- `release-please`: stage `awaiting-release-pr` until the release-please
  workflow succeeds on the merge commit. Then a merged Release Please pull
  request whose merge commit descends from the epic's merge moves the epic to
  `awaiting-release` (one release pull request can cover several epics); an
  open one keeps it waiting (with its CI and merge policy, `auto` or
  `human`); no release pull request at all means the epic released nothing,
  and it closes. Workflow runs GitHub only holds for approval
  (`action_required` with no jobs, usual on the bot's Release Please PR) are
  not a red CI: the PR's CI is unknown, it waits and gets the single
  close-and-reopen nudge instead of `release-failed`; a real failing run still
  is. In `awaiting-release` the newest release-please run on the
  release merge commit decides: `success` confirms and records the tag
  pointing at that commit, any other conclusion is `release-failed`, and a
  later successful re-run recovers it.
- `workflow`: the newest run of every named workflow on the merge commit must
  conclude `success`; one that fails is `release-failed` until a re-run
  succeeds.
- `command`: the probe runs as `sh -c <command>` in the repository with
  `LOTAN_EPIC_ID`, `LOTAN_MERGE_SHA`, `LOTAN_DEFAULT_BRANCH`,
  `LOTAN_PR_NUMBER` and `LOTAN_PR_URL` set. Exit 0 confirms, exit 75 is
  pending, anything else is `release-failed` and is retried every tick.

A stage still waiting after `timeout_minutes` becomes `release-failed`. Each
stage change is journaled once as `epic.closeout_updated`; an unchanged tick
writes nothing. The drain stays active for as long as the closeout holds, and
the tick report carries the closeout on the drain's `focuses[]` entry as
`closeout`. A closeout waiting on a person (`release-failed`, or a Release
Please pull request awaiting a `human` merge) is listed for the home-pane
alert, even on a paused tick or one with no free slot.

When the lifecycle requires acceptance, an OpenSpec epic with `epic/<id>`
ahead of the base ref is also held until its acceptance passes (or is waived)
at the branch tip. Its closeout reads `acceptance-queued` (status `pending`)
while the audit is due but no acceptance run is live at that tip: a paused
tick, no free slot, a held claim, a missing `acceptance_command` or a run
still on an older head all leave it queued. It reads `acceptance-running` only
once an acceptance run is live at the tip; a run that fails to start puts
`acceptance_json` back to `pending`.

An epic whose OpenSpec change is still active on the base ref is not held by
the OpenSpec guard while its closeout is in flight or `epic/<id>` is ahead of
the base ref: the change is archived on the integration branch and lands
with it. After the merge and release the guard is read again, fresh; if the
change is still active (the branch merged without archiving it), the closeout
is cleared with reason `openspec-active` and the epic stays held open on
OpenSpec. The guard also reads an `openspec=<change>` or
`openspec_change=<change>` token from the epic's notes when its metadata names
none.

Closing the epic clears its closeout (`epic.closeout_cleared`, reason
`closed`), and `epic.closed` carries the pull request number, merge commit and
release tag. A closeout whose epic was closed, blocked or deleted outside the
scheduler is cleared once `bd show` confirms it; a failed read keeps it for
the next tick. A step that cannot be answered (the remote, the fetch, the
count, a GitHub read, the pull-request create, or no GitHub client) holds the
epic open and reports why. The scheduler never merges anything and never
closes an epic over unmerged or unreleased work.

The gate itself lives in `internal/closeout`, shared with the Hub's server-side
closeout (`internal/hubcloseout`), so a hub-drained epic goes through the same
integration-pull-request, release and OpenSpec-guard stages. The Hub keeps its
bare full mirrors under `--workspace-dir` (a blobless mirror left by an older
version is re-cloned in full on its next sync; a missing mirror's first clone
runs in the background and the pass skips that repository until it is ready,
see [mirror persistence](./scheduler-web.md#running-the-hub-in-k3s)) and
stores the drain epic's closeout and consecutive failed-close count in
`hub_drains`; a nested epic's closeout is not persisted there, so its release
timeout restarts each pass.
The Hub's closeout pass runs every `--closeout-interval`
(`LOTAN_SERVER_CLOSEOUT_INTERVAL`, default `30s`), and the drain's `post-merge`
stage is what lets its dispatcher lease post-merge beads against the default
branch: it never infers integration from the tracker alone. Standalone
one-bead drains (`kind = "bead"`) do not go through epic closeout; instead,
the dispatcher removes them from `hub_drains` idempotently when a worker
`LeaseReport` reports a terminal completion or during dispatch reconciliation
once Dolt reports the bead `closed`, publishing `ChangeDrains`. Epic drains
(`kind = "epic"`) are never removed by the dispatcher; epic closeout owns them.

The Hub also closes out a drain epic whose `epic/<id>` already landed (it is
gone, or nothing is ahead of the default branch) while its OpenSpec change is
still active there, which the guard would otherwise hold forever. When that
epic is finished, unlabelled (not `no-auto` or `needs-human`), unstamped or
stamped `merged-pr`, and has no closeout in flight, the Hub archives the
change in a hookless worktree of its mirror off `origin/<default>` (the same
Go archiver as the PR closeout: delta specs synced into `openspec/specs/`, the
change moved to `openspec/changes/archive/YYYY-MM-DD-<change>/`), commits it
as `chore(openspec): archive <change> (<id>)`, pushes it without forcing to
`openspec-archive/<id>` and opens one pull request with that title against
the default branch, labelled `patch-only` while the repo's release train is
in patch-only. An open pull request already on that branch is adopted
instead. The pull request is stored as the drain's closeout (`pr-open`, with
`head` naming the archive branch), so the gate above tracks it, and the epic
closes once it has merged and the change is gone from the default branch. The
Hub never merges it. A refused or failed archive, push or create is logged
and counts as a failed close, so the third in a row parks the epic
`needs-human`.

### Reporting a closeout

A held epic is visible in each surface that reports drains:

- **Tick report:** `epic-integration` while the integration pull request is
  open or awaiting merge, `epic-closeout` while held in a release stage or
  `release-failed`. The drain's `focuses[]` entry carries `closeout`.
- **`lotan drain status`:** a `closeout:` line under the entry, and `, done`
  is omitted while a closeout is active. `--json` adds `entries[].closeout`
  (omitted when none; see the table above).
- **`lotan status`:** the same `closeout:` line under each drain, and
  `drains[].closeout` in `--json`.
- **Home pane:** with `[compact] enabled = true` and a live home pane, one
  fixed-wording line per episode, typed once after the reset settles:
  `epic release failed` for `release-failed`, or `epic release PR awaiting
  approval` for a `human` release PR. It names only the epic id and the
  phrase, never tracker or workflow text. Each alert is journaled as
  `epic.closeout_alerted` on the `_scheduler` journal, so a restart does not
  repeat it, and a new failure episode alerts again.
- **Conductor notice:** one WARN line per tick, for every fleet (headless
  ones included), naming each epic whose closeout this tick entered one of
  those two states: `N epic closeout(s) need a person: <epic>: <phrase>`.
- **Hub UI:** the Closed & drains row stays active with its stage and PR and
  release links (`release-failed` is highlighted), and Overview counts it in
  active drains.

The supervisor owns the rest. For a `pr-open` closeout it spawns one background
`release-mechanic` per epic in a clean temporary worktree on `epic/<id>`, which
archives the OpenSpec change when the merge gate applies, rebases, drives the
gate and the Release Please pull request, and never closes the epic. A
`release-failed` closeout is diagnosed and escalated, never blindly retried.
The procedure is in
[`.lotan/skills/lotan-supervisor.md`](../.lotan/skills/lotan-supervisor.md#proactive-epic-closeout-single-flight-background);
the release policy it reads is in
[Finished epics are closed](scheduler-lifecycle-selection.md#finished-epics-are-closed).

## The lotan drain commands

Every command works in drains mode. Global flags (`--repo`, `--config`,
`--state-dir`, `--json`) go before `drain`. Every refusal below is printed to
stderr, exits 2 and writes nothing to the journal. Exit 0 is success.
`<id>` is a bead id; `bd` resolves a short id and the full id is journalled.

In a hub-worker repository (`[server] mode = "worker"`), `add`, `remove`,
`list`, `status`, `allow`, `hold` and `unhold` act on lotan-server's shared drain list instead
of the local journal, authenticated with the hub's admin token
(`--hub-token-file PATH`, else `$LOTAN_HUB_ADMIN_TOKEN_FILE`, else `[server]
admin_token_file`, else `[server] token_file`); a per-worker token's HTTP 403 is reported with that advice. See
[Running a loop as a hub worker](scheduler-web.md#running-a-loop-as-a-hub-worker).

### lotan drain add

```sh
lotan drain add <epic|bead> [--if-absent] [--max-priority N] [--note TEXT]
```

Adds an epic drain, or a one-bead drain when the bead is not an epic. On an
epic it prints a preview: how many unfinished beads join, the ceiling, and the
`no-auto` beads that stay withheld until released with `drain allow`. With
`--json` the preview is a document; a one-bead add prints
`added one-bead drain <id> (P<n>)`.

With `--if-absent`, `drain add` is idempotent: it exits 0 and writes nothing when
the target is already a drain or is already covered by one, instead of refusing.
On an epic it enrols through the shared `drains.EnsureEpic` path and prints
`skipped drain <id>: already an active drain (existing ceiling and allowances
preserved)` (the existing ceiling is kept, never updated) or `skipped drain <id>:
already covered by active parent drain <parent>` on stdout; an epic that
contains an active drain, or has no unfinished child beads, is skipped with a
`warning: skipped drain <id>: …` line on stderr. A bead gets the same
already-drained / under-active-drain skips. With `--json` a skip is the usual
document plus `"skipped": true` and `"skip_reason"` (`already-drained`,
`beneath-active-drain`, `contains-active-drain` or `no-unfinished-children`);
both keys are absent otherwise. Every other refusal below, and every error,
still exits 2.

Adding an epic that is already a drain with `--max-priority N` updates its
ceiling and keeps its allowances; `--note` is refused there. Refusals, exactly as
printed:

- `<id> is closed — there is nothing left to drain` (the same line names
  `blocked`, the bead's status, when the bead is blocked)
- `<id> is beneath focused epic <epic> — a bead belongs to exactly one drain, so
  overlapping focuses are refused`
- `<id> contains focused epic <epic> — a bead belongs to exactly one drain, so
  overlapping focuses are refused`
- `<id> is already focused (set by <who> at <when>); …` for an epic drain with
  no ceiling that is added again without `--max-priority`; `lotan drain remove
  <id>` ends it
- `<id> is already a drain; …` for a one-bead drain; `lotan drain remove <id>`
  ends it
- `<id> already sits under active drain <epic>` for a bead beneath an epic drain
- `<id>: one-bead drains need [selection] mode = "drains"`
- `argument --max-priority: a one-bead drain takes no ceiling`
- `--note applies only when adding a drain` for `--note` on an epic update
- `must be an integer 0-4, got "<value>"` for a bad ceiling
- `<id>: <error>` when `bd` cannot show the bead

A missing `<id>` or an extra operand is a usage error (exit 2).

In a hub-worker repository `drain add` is the Hub's
`POST /api/v1/repos/{repoId}/drains`. The Hub re-reads the bead from Dolt and
refuses one labelled `needs-spec`, `needs-human` or a server or repository
`never_unattended` token with `409 guardrail-blocked`, for an admin and a
supervisor alike, and audits every outcome as `drain.add`.

#### Supervisor-admitted drains

A thin supervisor (`[server] enabled`) admits work through the same governed
Hub routes, never through a local drain list:

- `lotan supervisor drain add` is the Hub drain add above, with the same
  guardrail refusal.
- `lotan supervisor bead create --type bug --drain` files a fix bead and admits
  it as the repository's last shared drain in one call. A bead carrying a
  guarded label is refused `409 guardrail-blocked` and nothing is created.
  `--dedup-key KEY` stamps `dedup:KEY` and is refused
  `409 duplicate-fix-bead` (naming `existingBeadId`) while an unfinished bead
  carries it; `--fixes-bead ID` (or a dedup key alone) spends the rolling 24h
  `fix_bead` budget of that bead (default 3, `[supervisor.budgets]
  max_fix_beads_per_24h` in `lotan-server --supervisor-config`), past which
  the Hub answers `409 budget-exceeded`. Only an admin's `--override` passes
  a spent budget.

See [Server-backed supervisor actions](scheduler-web.md#server-backed-supervisor-actions)
for the routes, budgets and audit rows.

### lotan drain remove

```sh
lotan drain remove <id> [--note TEXT]
```

Ends one entry of either kind; `--note` is the recorded reason (default
`cleared by hand`). Refusals:

- `<id> is not a drain (no drain is active)`
- `<id> is not a drain (active: <id>, <id>)`

### lotan drain list

```sh
lotan drain list
lotan --json drain list
```

Lists every entry in journal order, one per line:
`<id> [<epic|bead>] ceiling <none|PN> <note>`; `no drain is active` when the list
is empty. With the global `--json` it prints an array of
`{id, kind, max_priority, note, set_at}` (`max_priority` is `null` without a
ceiling; `[]` when empty). `--json` after `list` is a usage error.

### lotan drain status

```sh
lotan drain status [<id>] [--json]
```

Measures every entry, or the one named, and prints a fixed-format report. Entries
come in rank order: ascending `bd` priority read fresh, ties in list order.
Sample report:

```text
mode: drains, 3 drain(s)
drain 1. tevel-aaa [epic] P0 ceiling P1 — Ship the thing
  4/9 closed, 2 workable
  blocked: tevel-aaa.3, tevel-aaa.4
  needs-human: tevel-aaa.5
  no-auto: tevel-aaa.6, tevel-aaa.7
  post-merge: tevel-aaa.9
  pulled in above ceiling: tevel-aaa.8
  blocked from outside: tevel-ext.1 (in_progress, P2), tevel-ext.2 (open, P0)
  note: release train
drain 2. tevel-bbb [bead] P2 ceiling none — One lone bead
  1/1 closed, 0 workable, done
drain 3. tevel-ccc [epic] P2 ceiling none — Quiet epic
  0/3 closed, 3 workable
```

The `waiting on`, `blocked`, `needs-human`, `no-auto`, `post-merge`, `pulled in above ceiling`,
`blocked from outside`, `wedged` and `note` lines appear only when non-empty; `, done` ends
the second line once every bead in scope is closed (never while a closeout is
in flight: see [Closing a finished epic](#closing-a-finished-epic)). A closeout
in flight adds a `closeout:` line after the counts, for example
`closeout: awaiting-release (PR #45 <url>, release run <url>)`. A `post-merge:`
line lists the drain's unfinished post-merge set (see
[Post-merge children](#post-merge-children)); like any closeout, the stage
`post-merge` keeps `, done` off. With an empty list the report is the
single line `no drain is active`.

Workable counts follow `bd ready`: a bead is not workable while any ancestor
epic up to and including the drained epic has an unfinished `blocks` blocker,
however deep it sits. When the drained epic itself is blocked, nothing in it is
workable and the report adds a `waiting on:` line naming each unfinished blocker
with its title, status and priority, for example
`waiting on: lotan-1k5ri "Release pipeline" (open, P1), lotan-xc5p6 (in_progress, P1)`
(`lotan drain status` prints the same line for hub drains; the JSON carries
`waiting_on`, and the hub's `progress.waitingOn`, with the same fields). A
blocked sub-epic inside the tree gates only its own descendants, and its
blockers stay in `blocked from outside`. Ancestors above the drained bead, and
the parent of a one-bead drain, are not considered.

A drain that is waiting on its own epic's blockers is **not wedged**: it resumes
by itself once they close, and the supervisor's `unblock` flow already reports
those blockers, so `wedged` stays off while `waiting on` is set.

A **wedged** epic drain is one that cannot move by itself: it is not done, no
bead in scope is workable (a post-merge bead still withheld does not count),
none is `in_progress`, and no closeout is progressing (none, `release-failed`
or `post-merge`), yet unfinished beads remain. Such a drain adds a
`wedged: <reason>` line naming what holds it, for example
`wedged: 0 workable, 0 in_progress; remaining beads held (blocked: tevel-aaa.3;
needs-human: tevel-aaa.5)`. The supervisor's `unblock` flow raises one
deduplicated `escalate` wake of kind `epic-wedged` per wedged epic
(`unblock|epic-wedged|<client_id>|<epic>`). The wake is level-triggered: it
clears once the epic is workable, in progress, actively closing out or done.
Where each wake comes from:

- a local loop's journal drains, measured by `lotan supervisor run`
  (skipped in a hub-worker repository, so a stale pre-worker journal raises
  nothing);
- a standalone hub client's board, read from its `DrainView.wedged` even when
  the drain has no outside blocker;
- the Hub's own shared drains (`hub_drains`), when `lotan-server` hosts
  `[flows.unblock]`: the server measures them and raises one wake per wedged
  epic under client `hub:<hub_repo_id>`, so the key is
  `unblock|epic-wedged|hub:<hub_repo_id>|<epic>` however many workers are
  attached. Worker clients' own boards are ignored, so wakes never duplicate.

`epic-wedged` is a judgeable wake: a thin supervisor whose LLM is up opens
its escalation `triaging`, hidden from the operator's attention badges, while
the LLM verifies the hold. The record pages the operator as `needs_decision`
only when the LLM promotes it (`lotan supervisor escalation update
--escalate`) or its triage deadline passes (`triage_timeout_seconds`, 240 s
from delivery, once extendable with `lotan supervisor triage extend`), or
at once when the harness is down or `triage_timeout_seconds = 0`.

The thin supervisor's status collector also reports each unfinished wedged
standalone drain as the anomaly `status:wedged:<label>:<epic>`.

The `deploy` flow (local and server-hosted) withholds the same post-merge
set: an unfinished `deploy` bead in it stays not unblocked, with no pending
approval card and no deploy run, until its epic's closeout reaches
`post-merge`, even without an explicit `blocks` edge.

#### Worker-mode `lotan drain status`

In a hub-worker repository `lotan drain status` reads the Hub's
`GET /api/v1/repos/{repoId}/drains` and prints one summary line per drain in
dispatch order (see [Ordering](#ordering)), each with its drain bead's priority
`P<n>` as the standalone report shows it, followed by the same two-space
indented detail lines when present:

```text
app-5 [epic] P1 1/3 closed, 1 workable, 0 blocked, 0 need a person
  closeout: post-merge (PR #100 <url>)
  post-merge: app-5.2, app-5.3
app-7 [epic] P2 11/15 closed, 0 workable, 1 blocked, 3 need a person
  blocked: app-7.15
  needs-human: app-7.12, app-7.14, app-7.15
  wedged: 0 workable, 0 in_progress; remaining beads held (blocked: app-7.15; needs-human: app-7.12, app-7.14, app-7.15)
```

The lines come in the order `closeout:`, `blocked:`, `needs-human:`,
`no-auto:`, `post-merge:`, `wedged:` (`wedged: yes` when the Hub sends no
reason). `closeout:` still prints when the Hub could not measure the drain
(its tracker unreachable, `progress` null): the summary then falls back to
the `lotan drain list` line. All text is control-scrubbed. `--json` prints
the Hub's `HubDrainList` protojson unchanged, whose `progress` carries
`postMerge`, `wedged` and `wedgedReason` beside `closeout`; see
[Hub drain progress fields](scheduler-web.md#hub-drain-progress-fields).

A run whose bead a worker sets to `bd` status `blocked` without calling
`lotan blocked` is parked on the next tick: the scheduler journals
`run.blocked` with reason `bd status is blocked`, the park phase culls its pane
and the slot is free for other work. The bead's `blocked` status is left as it
is. When `bd` later shows it workable with no open `blocks` dependency, the
scheduler journals `run.unblocked` and the run can resume. A block with any
other reason (from `lotan blocked --reason`) stays until it is cleared
explicitly. See [Blocked runs](scheduler-input-failures-1.md#blocked-runs).

`--json` prints one document, schema `lotan.drain.status/v1`, two-space
indented. Every list is sorted by id and is `[]`, never `null`; the same tracker
state gives byte-identical output.

| Field                 | Type        | Meaning                                                      |
| --------------------- | ----------- | ------------------------------------------------------------ |
| `schema`              | string      | `lotan.drain.status/v1`                                    |
| `mode`                | string      | the admission mode                                           |
| `entries`             | array       | one object per entry, in rank order                          |
| `entries[].id`        | string      | the drain's bead id                                          |
| `entries[].kind`      | string      | `epic` or `bead`                                             |
| `entries[].title`     | string      | the bead's title                                             |
| `entries[].status`    | string      | the bead's `bd` status                                       |
| `entries[].priority`  | number      | the bead's own priority, read fresh (99 when it has none)    |
| `entries[].rank`      | number      | 1-based position in the report                               |
| `entries[].max_priority` | number or null | the ceiling; `null` without one and for a one-bead drain |
| `entries[].note`      | string      | the note recorded when it was added                          |
| `entries[].total`     | number      | non-epic descendants in scope (a ceiling keeps only those at or above it); 1 for a one-bead drain |
| `entries[].closed`    | number      | closed beads in scope                                        |
| `entries[].workable`  | number      | open beads in scope whose blockers are all closed            |
| `entries[].blocked`   | string[]    | in-scope beads with status `blocked`                         |
| `entries[].needs_human` | string[]  | in-scope beads labelled `needs-human`                        |
| `entries[].no_auto`   | string[]    | unfinished beads labelled `no-auto` (empty for a one-bead drain) |
| `entries[].pulled_in` | string[]    | unfinished beads outside a ceiling that in-scope work waits on |
| `entries[].outside`   | object[]    | unfinished blockers outside the scope: `{id, status, priority}` |
| `entries[].done`      | boolean     | `closed` equals `total`                                      |
| `entries[].closeout`  | object      | the epic's closeout in flight: `stage`, `pr_number`, `pr_url`, `pr_ci`, `merge_sha`, `release_mode`, `release_pr_merge`, `release_pr_number`, `release_pr_url`, `release_run_id`, `release_run_url`, `release_tag`, `detail`, `updated_at` (empty fields omitted); absent when none, and `done` is then `false` |
| `entries[].post_merge` | string[]   | the drain's unfinished post-merge set; omitted when empty     |
| `entries[].wedged`    | boolean     | `true` on a wedged epic drain; omitted otherwise             |
| `entries[].wedged_reason` | string  | what holds a wedged drain; omitted when not wedged           |

Naming an id that is not an entry is refused with
`<id> is not a drain (active: <id>, <id>)`; a tracker failure is refused naming
the entry and exits 2, and one that never reached the tracker (the Dolt server
unreachable, or a transport failure) says `tracker unreachable, no drain measured`.
The trees of every epic drain are read together before any drain is measured: two
`bd list` calls in all (the tracker's parent-child edges, then the records of every
node, split every 500 ids), plus one `bd show` per drain bead and per blocker
outside a tree. The cost does not grow with the number of drains or the depth of
their trees, and a tracker that is down fails the first read instead of partway
through the report. Skills and scripts measure the drain list only through
`lotan drain status`, never through the journal or the tracker.

### lotan drain hold and unhold

```sh
lotan drain add <id> --hold [--hold-reason TEXT]
lotan drain hold <id> [--reason TEXT] [--json] [--hub-token-file PATH]
lotan drain unhold <id> [--json] [--hub-token-file PATH]
```

A hub drain's closeout can be held: the drain keeps building its children, but
the hub suppresses acceptance, eval nudges, merge and closeout until the hold is
released. `drain add --hold` admits the drain already held, `drain hold` parks
an active one (the optional reason replaces any earlier one) and `drain unhold`
releases it. Holds are `lotan-server` state
(`PUT /api/v1/repos/{repoId}/drains/{beadId}/hold`) and need the hub's admin
token: a supervisor or per-worker token gets `403`, and the error names
`--hub-token-file`. In a standalone repository these verbs are refused (exit 2), and
`--hold` on `drain add` is refused the same way. `--hold-reason` without
`--hold`, or a reason over 256 bytes, is a usage error (exit 2). A hold on a bead
that is not an active drain answers `404 not-drained`, with a hint to list the
drains. `--json` prints the updated hub drain entry (`holdCloseout`,
`holdReason`, `heldBy`).

`lotan drain status` shows an active hold as `  hold: closeout held by <actor>:
<reason>` under the drain, and its `--json` entries carry the same fields.

### lotan drain allow

```sh
lotan drain allow <bead> [<bead>...] [--note TEXT]
```

Releases each named `no-auto` bead for unattended work under the active epic
drain that contains it, or else the one drain whose ceiling pulls it in. It takes
one or more bead ids and an optional note; `--max-priority` and `--clear` are
usage errors, and no bead id is a usage error. It journals one
`focus.bead_allowed` event per bead, in argument order, after every bead
resolved; the allowance ends with the drain. Refusals:

- `no focus is set — there is nothing for an allowance to apply to`
- `<bead> is not inside any focused epic (<epic>, <epic>)`
- `<bead> is pulled in by more than one focused drain (<epic>, <epic>) — an
  allowance attaches to exactly one drain`
- `<epic>: <error>` when the tracker listing fails

A journal write that fails partway prints the write error, then a line
beginning `lotan: <n> of <m> allowance(s) journaled before the failure; not
journaled: <bead>, <bead> …`, and exits 2; run `lotan drain allow` again for
the beads not journaled.

### lotan drain deploy-auth

```sh
lotan drain deploy-auth [--json] [--hub-token-file PATH] \
  [--for DURATION | --expires RFC3339 | --no-expiry | --revoke] \
  [--note NOTE] [repo]
```

Inspects (no mutation flag), grants or replaces (`--for`, `--expires`, or
`--no-expiry`), or revokes (`--revoke`) a repository's blanket deploy
authorization. There is no default TTL: a grant requires exactly one lifetime
flag, with `--no-expiry` as the explicit opt-in for an open-ended grant. A
re-grant replaces the active grant, and `--note` is at most 256 bytes.
`--note` alone is refused (exit 2): it needs a grant or revocation flag.

`--json` outputs `lotan.drain.deploy-auth/v1` with `schema`, `source`,
`repo_root`, `hub_repo_id` (when hub-backed), `active`, `effective`, `status`
(`none`, `active`, `expired`, `revoked`, or `unavailable`), `deploy_hold`,
`hold_reason`, `reason`, `evaluated_at`, `grant` (`grant_id`, `granted_by`,
`granted_at`, `expires_at`, `no_expiry`, `note`), and revocation fields
(`revoked_by`, `revoked_at`, `revoke_note`). `effective` is the only field a deploy gate may act on: `active && !deploy_hold`,
and false whenever the hub (or its mirror) reports `effective` false.

**Standalone vs hub trust boundaries:**

- **Worker panes (`$LOTAN_RUN`):** Mutations exit 2 inside a worker pane. A
  worker pane may inspect only: under `$LOTAN_HUB_LEASE` it reads the read-only
  hub mirror (`<StateDir>/hub-state/deploy-auth.json`), otherwise the hub
  (`GET /api/v1/repos/{repoId}/deploy-auth`), otherwise the standalone
  `_scheduler` journal.
- **Hub-worker repositories:** Mutations (`PUT` / `DELETE /api/v1/repos/{repoId}/deploy-auth`)
  go to `lotan-server` using its admin token (`--hub-token-file` or configured
  hub admin token), never to the local journal.
- **Standalone repositories:** Mutations and inspections read and write the
  local `_scheduler` journal directly.
- **`lotan status`:** in a hub-worker repository (or under `$LOTAN_HUB_LEASE`)
  its deploy-auth line and `deploy_auth` JSON come from the host's hub mirror,
  offline and fail closed (a future `observed_at` is stale), not the local
  journal; `lotan drain status` reads the hub.

## Detached drain daemons

`lotan drain start|stop|restart|logs` run a drain conductor (`lotan serve`)
without a terminal pane. The daemon holds the repository's `loop.lock`, logs to
`<state dir>/drain.log` (`0600`), and spawns its workers in the configured
multiplexer exactly as `lotan serve` does. The target is a path or a registered
repository (alias, `owner/repo` or unique basename, see `lotan repo list`); it
defaults to `--repo`, else the working directory's repository. Passing both
`--repo` and a positional target, or `--all` with a target, exits `2`.

```sh
lotan drain start lot          # idempotent: already_running when the lock is held
lotan drain logs lot --lines 50 -f
lotan drain stop lot           # SIGTERM, then waits for loop.lock to release
lotan drain stop lot --force   # SIGKILL if it has not released after 10 seconds
lotan drain start --all        # registered repositories with an active drain or autostart
```

`stop` and `restart` leave worker panes running. When started from a `herdr-core`
terminal whose `herdr.space` label is set (and `LOTAN_HERDR_SPACE` is not already
in the environment), a detached `setsid` daemon captures that space into
`LOTAN_HERDR_SPACE` (best effort) so workers continue appearing in the workspace
after the spawning terminal exits; explicit `[multiplexer] space` overrides it.
When a repository has an installed OS service (see below), `start`, `stop` and
`restart` go through the service manager instead, so it does not restart a daemon
you just stopped.

### Registry, services, and up / down

`lotan repo` keeps `~/.lotan/repos.json` (`0600`). Runtime commands in a Git
repository register it automatically; `lotan repo register [PATH] [--alias NAME]
[--autostart]` adds one explicitly, `alias` and `autostart` change an entry, and
`unregister` forgets it without touching its files. Aliases are globally unique.
Boot and `--all` selection cover repositories with an active drain or
`autostart` set. A target that matches more than one repository fails with
exit `2`, listing every path.

`lotan service install [TARGET ... | --all] [--no-start]` installs a per-repository unit
(`lotan service uninstall [TARGET ... | --all]` removes it and `lotan service status [--json]`
reports it): `lotan-drain@.service` under `systemd --user` on
Linux (`KillMode=process`, `Restart=on-failure`), or a LaunchAgent on macOS
(`AbandonProcessGroup=true`). Neither ever kills worker panes. Install captures
`PATH`, multiplexer socket/session variables, and `LOTAN_HERDR_SPACE` (from the
environment, or best-effort from the live `$HC_TERMINAL_ID`'s `herdr.space`
label when unset) into the unit's environment so `herdr-core` workers appear in
the workspace across restarts and reboots. Without a service manager, the
`setsid` path above is used.

`lotan service refresh [TARGET ... | --all] [--json]` re-renders each installed
unit with the live environment (a fresh `PATH` and multiplexer variables): it
atomically rewrites `service.env` (`0600`) on Linux, rewriting the shared
template unit and running `daemon-reload` only when the lotan executable moved,
and the LaunchAgent plist's `EnvironmentVariables` and `ProgramArguments` on
macOS. It never enables, disables, starts, stops or restarts a unit, so
running worker panes are untouched and the new environment applies at the
unit's next start. Without a target it covers every installed unit; a target
with no installed unit is reported in its `error` and exits non-zero.
`lotan update` runs the same refresh after a successful swap and after
`update --assets-only` when units are installed; it is best-effort (an
unavailable service manager or a failed unit is a `service_warnings` entry of
the update document and a `warning:` line, never a rollback or a failed update;
run `lotan service refresh` to retry).

`lotan up [TARGET ... | --all] [--no-supervisor]` ensures the supervisor pane
is running (see [`scheduler-enterprise.md`](scheduler-enterprise.md#supervisor-launch-settings))
and starts each target's drain. `lotan down [TARGET ... | --all] [--supervisor]
[--force]` stops the drains and leaves workers running; the supervisor pane
stops only with `--supervisor` or `--all`.

## Research auto-drain

When a Research run publishes an epic under `handoff=planning-pr` and the
requester did not opt out at approval, the epic joins the drain list with note
`research:<change>`. An interactive run calls
`lotan drain add --if-absent <epic> --note "research:<change>"` itself; a
scheduler-dispatched run reports `research.end` with `drain=yes`, and the host
scheduler enrols the epic under `focus.lock` on completion, before reap and
spawn in the same tick. The enrolment is best-effort: a warning skip or error is
reported with the manual `lotan drain add <epic>` command and never blocks
completion. `branch` and `local-copy` publishes, and any opt-out, add nothing.

## One fleet per repository

A repository has one fleet. A pause is fleet-wide: `lotan pause` stops
admission for the whole fleet while runs in flight keep draining, and a
domain-scoped pause written by an earlier binary is honoured as fleet-wide until
`lotan pause --clear` lifts it. The hub dashboard shows that one fleet's board,
with the drain list and each entry's progress. A Research request needs only a
registered fleet: a bead is not refused for carrying no domain label.

## Telemetry

Runs carry `lotan.drain.epic`, the id of the drain entry the run was admitted
under: the drain epic, or the bead itself for a one-bead drain. It sits beside
`lotan.epic.root`, which is unchanged. The fleet dashboard filters on it through
the `$drain` variable; see
[`shachar-observability.md`](../.agents/docs/reference/shachar-observability.md)
for the attribute and the dashboard.
