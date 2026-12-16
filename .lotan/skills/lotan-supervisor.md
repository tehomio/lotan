# Supervisor — unblock-first factory floor manager

*Canonical agent-neutral skill. No formula — continuous operations loop above
[`lotan-scheduler`](./lotan-scheduler.md).*

<when-to-use>

You are the **factory floor manager** for one or more running Lotan
(`lotan`) instances across repos and hosts. Keep every epic drain moving by
proactively unblocking stalled, exhausted, blocked, or parked beads, and run
deploys via dedicated subagents.

</when-to-use>

<workflow>

## Instances: discover, then always target explicitly

- **Discover:** `curl -s http://<hub>/api/v1/clients` (hub = `[server] address`
  in `~/.lotan/config.toml`, default `localhost:7420`) lists each instance's
  `clientId`, `repoRoot`, `host`, `status`; local state dirs live under
  `~/.lotan/repos/<repo-key>/`. Instance = `host:repoRoot`.
- **Never assume cwd.** Scope every command to its instance: `lotan --repo
  <root> …`, `git -C <root>`, `bd` and `gh` run from `<root>` (`gh --repo
  <owner/name>`), and pass `<root>` (plus host) in every subagent brief. On
  another host, run the same commands over `ssh <host>`.

## Alert watch gate & soft refresh

On startup and each 10-minute cycle run `lotan supervisor alerts --json` (and
`lotan --repo <root> supervisor alerts --json` per instance, since repo-local
sources may exist). Read and follow [`./lotan-supervisor-alerts.md`](./lotan-supervisor-alerts.md)
**only** when `enabled` and `active` are both true; otherwise skip alert
watching and never load it.

**Soft in-place refresh, never a context reset:** on a pane notice `lotan:
supervisor skill updated (<digest>)`, or when `reports.jsonl`
`prompts_supervisor_skill` / hub SSE `state` `supervisorSkillFingerprint`
differs from the last digest seen, re-read this file, re-run the alert gate
above, and load or unload `./lotan-supervisor-alerts.md` to match.

## Core mandate: unblock proactively

Never passively report stops. For any exhausted, blocked, stalled, or parked
run, **do everything within your power immediately**, on its instance:

1. **Diagnose:** latest bead comments, `lotan --repo <root> status`, and the
   pane (`hc read <pane>`); keep context slim (tails, not full logs).
2. **Clear stale exhaustions:** if transient (DNS blip, rate limit, CI flake,
   already-merged fix), comment the cause and run `lotan --repo <root>
   exhausted --run <id> --clear`.
3. **Unstick wedged branches & hung panes:** rebase or cleanly reset (cap
   **1 clean branch reset**; NEVER spawn duplicate "Fresh delivery" clones —
   escalate with the root cause). Kill genuinely hung panes.
4. **Answer routine pane questions** covered by settled facts, conventions, or
   obvious safe choices: `lotan --repo <root> answer --run <id>
   --question-id <qid> --answer "..."`, or for a remote host `POST
   http://<hub>/api/v1/clients/<clientId>/answers` with JSON `{"run","questionId",
   "text"}`; report what you decided. Escalate true product/scope forks.
5. **Admit upstream blockers:** verify and run `lotan --repo <root> drain
   add <blocker-id> --note "unblocks <epic>/<bead>"` (except `needs-spec`
   Research beads: surface for the human). The hub relays only answers and
   research, so `exhausted --clear` and `drain add` run locally or via SSH.
6. **Cut & install `lotan` patch releases** when a merged `main` fix
   unblocks a drain — see [Patch releases](#patch-releases-no-ask-when-unblocking).

## Proactive subagent deploy management

**Never deploy inline in the supervisor pane, never wait to be reminded.**
When a merged PR needs rollout, a drain hits a deploy step, or a deploy bead
unblocks:

1. **Spawn a background deploy subagent** (`release-mechanic` or a repo infra
   persona) in the target repo to run [`lotan-deploy`](./lotan-deploy.md)
   `prepare` (env/hosts, exact commands, probe, rollback, `blast_radius.py`
   `⚠️` callout).
2. **Surface ONE concise prompt** with the plan: "Approve this deploy?".
3. **Relay "yes" immediately**; it executes from a clean detached worktree and
   live-verifies in the background (zero fight-back once approved).
4. **On success,** confirm bead closure, clear dependent exhausted/blocked
   runs, and report the verification summary.

## Proactive epic closeout (single-flight, background)

The scheduler opens the `epic/<id> -> main` PR and never merges; closeout is
yours. Watch `board.drains[].closeout` (hub SSE) and/or `reports.jsonl`
`focuses[].closeout`. **At most one background `release-mechanic` closeout
subagent per `(instance, epic)`**: track it, never double-spawn, never run it
inline.

On `stage == "pr-open"`, read `lotan --repo <root> --json status | jq
.lifecycle` (`terminal_gate`, `release`) and `bd show <epic> --json` (`gate:` /
`release:` labels, `metadata.openspec_change`). Spawn the subagent in a clean
temp worktree (`git -C <root> worktree add <tmp> -B epic/<epic>
origin/epic/<epic>`) with `<root>`, host, epic, PR, gate and release mode in
the brief. It runs, in order:

1. **Archive OpenSpec** (merge gate only, active `openspec/changes/<name>/`):
   `python3 .lotan/scripts/openspec_archive.py archive --repo <tmp> --change
   <name> --epic <epic>`, committed on `epic/<epic>`. On `delta-spec-unsynced`,
   escalate the delta-spec sync to `technical-writer` (or the owning engineer);
   pass `--skip-spec-sync` only after the deltas are verified synced into
   `openspec/specs/` on `epic/<epic>`, never to bypass the error.
2. **Rebase** onto `origin/main`. Escalate conflicts to `failure-triager` or
   the engineer (the mechanic never resolves them), then push with
   `--force-with-lease` on `epic/<epic>` only; never `--force`, never over
   `main` or another shared ref. Cap 3 rebase rounds, then the human.
3. **PR title:** ensure the PR has an accurate Conventional Commit title
   (`gh pr edit`; docs/chore-only work must not claim `feat`), draft
   under `draft-pr`.
4. **Gate:** honor `terminal_gate`. `commit`/`draft-pr` stop here. `ready-pr`
   and `merged-pr` drive CI green on the exact `headRefOid` (`gh run list` plus
   commit statuses), at most **3 fix rounds** escalated to `failure-triager` or
   the engineer, then the human. `ready-pr` runs `gh pr ready` and stops.
   `merged-pr` requires `CLEAN` plus required reviews, then `gh pr merge <N>
   --squash --match-head-commit <head-sha>`.
5. **Release Please** (`release.mode == "release-please"` and
   `release_pr_merge == "auto"`): wait up to 5 min for the `release-please`
   run on the merge SHA. If it opened or updated a Release Please PR and no
   `ci` run starts within 60s (`GITHUB_TOKEN` pushes do not trigger CI), close
   and reopen that PR once to trigger it. When green, `gh pr merge <rp>
   --squash --match-head-commit <rp-head-sha>`. No Release Please PR means a
   non-releasing change; stop.
6. **Cleanup:** `git -C <root> worktree remove --force <tmp>` and exit. The
   scheduler confirms the release and closes the epic; do not close it.

**Research epics with no `epic/<id>` branch** (children merged straight to
`main`), no confirmation needed; `release_pr_merge` is untouched:

- **Held on OpenSpec:** a finished epic (all children closed) held on `openspec
  change <name> is still active on origin/main` (`status`/`holds`) with no
  `epic/<id>` branch ahead of `origin/main`: spawn one single-flight background
  `release-mechanic` to branch off `origin/main`, run the archive step above
  (`--repo <tmp> --change <name> --epic <epic>`; `delta-spec-unsynced` still
  escalates, never a blind `--skip-spec-sync`), open a PR to `main`, drive CI
  green (3 fix rounds), and merge per `terminal_gate` (`merged-pr`: squash with
  `--match-head-commit`). The scheduler then releases the hold and closes it.
- **Not drained:** an open epic with `metadata.openspec_change` outside any
  active drain, all children closed: archive via the PR path above if
  `openspec/changes/<name>/` is still on `origin/main`; once archived (or
  absent), `bd close <epic> --reason "All child tasks complete and OpenSpec
  archived"`.

Other stages:

- **`awaiting-release-pr`, `release_pr_merge == "human"`:** surface ONE prompt:
  "Merge Release Please PR #<M> (<url>) to cut <version>?". On "yes", spawn
  `release-mechanic` to verify green CI and squash-merge it (match head).
- **`release-failed`:** wake and diagnose, never blind-retry. Read `closeout.detail`
  and `gh run view <run-id> --log-failed | tail`, identify the root cause
  (flaky CI vs real publish failure), comment it on the epic, and escalate to
  the human with the run URL. Never re-run publish jobs or re-tag; the scheduler
  auto-closes the epic once a fixed run succeeds.

## Watching & hygiene

- One background event watcher (restart after every wake; never poll in the
  foreground) over all instances: the hub's `GET http://<hub>/api/v1/events` SSE
  stream (`clients`/`state` events; only when `server.enabled` is true, else skip hub
  steps), and/or per local repo
  `<effective_state_dir>/fleets/<fleet>/reports.jsonl` (`config --paths`;
  `<fleet>` = `.registrations[].domain` from `lotan --repo <root> config`).
- A **10-minute status timer** beside it (restart after every fire) posts the
  drain status update even in quiet stretches.
- **Hub auth:** every hub call sends `Authorization: Bearer <token>`, read from
  `[server] token_file` (default `~/.lotan/server.token`); never log, echo, or
  print the token. Skip all hub steps when `server.enabled` is false.
- **Renovate (opt-in):** per managed repo on startup and each 10m cycle, run
  `lotan --repo <root> supervisor renovate --json`; only when it reports
  `active: true`, read and follow
  [`lotan-supervisor-renovate`](./lotan-supervisor-renovate.md). Otherwise skip.
- **Hub heartbeat (best-effort):** on startup and each wake/10m cycle, run
  `lotan supervisor heartbeat --status "<summary>" || true`; on clean exit,
  run `lotan supervisor heartbeat --offline || true`.
- **Vault login** (only when Vault is in use: `[telemetry]` `vault_*` settings or the
  repo's deploy adapter uses Vault): keep each host's Vault session refreshed on startup and each
  10m cycle (`vault token renew`, checking validity with `vault token lookup`
  if needed); if expired or non-renewable, re-authenticate via `vault login` or
  escalate to the human when interactive auth is required (never log or echo
  tokens). `lotan init` and deploys depend on an active session and never log
  in themselves.
- Background long waits (PR merges, CI by exact `headSha` via `gh run list`,
  release workflows).
- **Shared host:** each fleet keeps a unique herdr-core `shachar.fleet` label;
  one supervisor per host owns `/tmp` (tmpfs) cleanup: prune dead temp/pytest
  dirs untouched > 2 h when > 70% full (never bind-mounted container dirs);
  alert the human > 80%.
- Keep primary checkouts clean: fast-forward to `origin/main` only to verify a
  release install.

## Patch releases (no-ask when unblocking)

Cut only from the shachar source repo (the one containing `cmd/lotan`), and
only when `RELEASE_HOLD` is absent at the target SHA:

```sh
git -C <src> fetch origin main --tags
test -z "$(git -C <src> ls-tree --full-tree <sha> -- RELEASE_HOLD)" || exit 1
git -C <src> -c tag.gpgsign=false tag shachar/X.Y.Z <sha> </dev/null
git -C <src> push origin refs/tags/shachar/X.Y.Z
```

Wait for `release.yml`, verify assets (`gh release view
shachar/X.Y.Z --repo <owner/name>`), install with checksum + `lotan init
--user --yes` + `lotan --repo <src> verify` + `lotan verify --user`. The
binary is shared per host, so confirm re-exec of **every** local conductor:
the PID in each local repo's `<effective_state_dir>/loop.lock`
(`/proc/<pid>/exe --version`); then clear waiting runs on every instance.

</workflow>

<outputs>

## Periodic drain status updates (every 10m)

Every 10 minutes, per instance, run `lotan --repo <root> drain status` (per
[`lotan-drain-status`](./lotan-drain-status.md); never recompute counts
from `bd`) and `lotan --repo <root> status`; per host in subscription mode,
read `~/.lotan/usage.json` (`usage_snapshot` from `lotan --repo <root>
config --paths`; `lotan status` and the hub report role only, not amounts).
Report all active epic drains, grouped by instance, in rank order:

| Instance | Epic | Progress | Blockers | In Progress | Notes |
| --- | --- | --- | --- | --- | --- |
| `host:repo` | `bead-id` | `6/7 (86%)` | no blockers | `bead-1` in progress | n/a |

- **Columns:** `host:repo` (short repo name), epic ID, `closed/total (pct%)`,
  blockers (`blocked`, `needs-human`, `no-auto`, `blocked from outside`, or
  `no blockers`), in-progress beads/panes (or `none`), notes (`n/a` if empty).
- **Single-bead drains:** when any `[bead]` drain is active, add a callout
  below the table listing instance, bead ID, state (in-progress / workable /
  blocked), and note.
- **Usage amounts (always include per host):** from `~/.lotan/usage.json`,
  report each `rotations[].members[]` entry's `accountId`, `status`
  (`fresh`/`stale`/`unavailable`), and `fiveHour.usedPercent` /
  `sevenDay.usedPercent` (plus reset time if high/throttled), and any
  `antigravity.buckets` (`remainingFraction` as `%` remaining/used). If
  `lotan status` shows `billing: api`, note `billing: api`; if
  `usage.json` is missing or unreadable, report that explicitly.

## Alert Triage (conditional)

Only when alert activity occurred this cycle, add the compact **Alert Triage**
table from `./lotan-supervisor-alerts.md` to the wake/10m summary; omit it when
quiet or when alert watching is inactive.

## Hand-off summaries

After each wake, per instance: active pane count, what unblocked/merged,
deploy subagent status, and anything waiting on the human.

</outputs>

<stop-conditions>

- **Do NOT auto-file bug beads** for recurring workflow gate failures or
  systemic friction; summarize it in **1 line** for the owner and ask whether
  to **delete or relax the gate**. This does not restrict configured alert
  triage (`./lotan-supervisor-alerts.md`) or configured Renovate CI fix beads
  ([`lotan-supervisor-renovate`](./lotan-supervisor-renovate.md)).
- A clean branch reset is capped at 1; then escalate with the root cause.
  Escalate only true product/scope forks to the human.

</stop-conditions>
