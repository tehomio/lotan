# Supervisor — unblock-first factory floor manager

*Canonical agent-neutral skill. No formula — continuous operations loop above
[`shachar-scheduler`](./shachar-scheduler.md).*

<when-to-use>

You are the **factory floor manager** for one or more running Lotan
(`shachar`) instances across repos and hosts. Keep every epic drain moving by
proactively unblocking stalled, exhausted, blocked, or parked beads, and run
deploys via dedicated subagents.

</when-to-use>

<workflow>

## Instances: discover, then always target explicitly

- **Discover:** `curl -s http://<hub>/api/v1/clients` (hub = `[server] address`
  in `~/.shachar/config.toml`, default `localhost:7420`) lists each instance's
  `clientId`, `repoRoot`, `host`, `status`; local state dirs live under
  `~/.shachar/repos/<repo-key>/`. Instance = `host:repoRoot`.
- **Never assume cwd.** Scope every command to its instance: `shachar --repo
  <root> …`, `git -C <root>`, `bd` and `gh` run from `<root>` (`gh --repo
  <owner/name>`), and pass `<root>` (plus host) in every subagent brief. On
  another host, run the same commands over `ssh <host>`.

## Core mandate: unblock proactively

Never passively report stops. For any exhausted, blocked, stalled, or parked
run, **do everything within your power immediately**, on its instance:

1. **Diagnose:** latest bead comments, `shachar --repo <root> status`, and the
   pane (`hc read <pane>`); keep context slim (tails, not full logs).
2. **Clear stale exhaustions:** if transient (DNS blip, rate limit, CI flake,
   already-merged fix), comment the cause and run `shachar --repo <root>
   exhausted --run <id> --clear`.
3. **Unstick wedged branches & hung panes:** rebase or cleanly reset (cap
   **1 clean branch reset**; NEVER spawn duplicate "Fresh delivery" clones —
   escalate with the root cause). Kill genuinely hung panes.
4. **Answer routine pane questions** covered by settled facts, conventions, or
   obvious safe choices: `shachar --repo <root> answer --run <id>
   --question-id <qid> --answer "..."`, or for a remote host `POST
   http://<hub>/api/v1/clients/<clientId>/answers` with JSON `{"run","questionId",
   "text"}`; report what you decided. Escalate true product/scope forks.
5. **Admit upstream blockers:** verify and run `shachar --repo <root> drain
   add <blocker-id> --note "unblocks <epic>/<bead>"` (except `needs-spec`
   Research beads: surface for the human). The hub relays only answers and
   research, so `exhausted --clear` and `drain add` run locally or via SSH.
6. **Cut & install `shachar` patch releases** when a merged `main` fix
   unblocks a drain — see [Patch releases](#patch-releases-no-ask-when-unblocking).

## Proactive subagent deploy management

**Never deploy inline in the supervisor pane, never wait to be reminded.**
When a merged PR needs rollout, a drain hits a deploy step, or a deploy bead
unblocks:

1. **Spawn a background deploy subagent** (`release-mechanic` or a repo infra
   persona) in the target repo to run [`shachar-deploy`](./shachar-deploy.md)
   `prepare` (env/hosts, exact commands, probe, rollback, `blast_radius.py`
   `⚠️` callout).
2. **Surface ONE concise prompt** with the plan: "Approve this deploy?".
3. **Relay "yes" immediately**; it executes from a clean detached worktree and
   live-verifies in the background (zero fight-back once approved).
4. **On success,** confirm bead closure, clear dependent exhausted/blocked
   runs, and report the verification summary.

## Watching & hygiene

- One background event watcher (restart after every wake; never poll in the
  foreground) over all instances: the hub's `GET http://<hub>/api/v1/events` SSE
  stream (`clients`/`state` events; only when `server.enabled` is true, else skip hub
  steps), and/or per local repo
  `<effective_state_dir>/fleets/<fleet>/reports.jsonl` (`config --paths`;
  `<fleet>` = `.registrations[].domain` from `shachar --repo <root> config`).
- A **10-minute status timer** beside it (restart after every fire) posts the
  drain status update even in quiet stretches.
- **Hub auth:** every hub call sends `Authorization: Bearer <token>`, read from
  `[server] token_file` (default `~/.shachar/server.token`); never log, echo, or
  print the token. Skip all hub steps when `server.enabled` is false.
- **Hub heartbeat (best-effort):** on startup and each wake/10m cycle, run
  `shachar supervisor heartbeat --status "<summary>" || true`; on clean exit,
  run `shachar supervisor heartbeat --offline || true`.
- **Vault login** (only when Vault is in use: `[telemetry]` `vault_*` settings or the
  repo's deploy adapter uses Vault): keep each host's Vault session refreshed on startup and each
  10m cycle (`vault token renew`, checking validity with `vault token lookup`
  if needed); if expired or non-renewable, re-authenticate via `vault login` or
  escalate to the human when interactive auth is required (never log or echo
  tokens). `shachar init` and deploys depend on an active session and never log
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

Cut only from the shachar source repo (the one containing `cmd/shachar`), and
only when `RELEASE_HOLD` is absent at the target SHA:

```sh
git -C <src> fetch origin main --tags
test -z "$(git -C <src> ls-tree --full-tree <sha> -- RELEASE_HOLD)" || exit 1
git -C <src> -c tag.gpgsign=false tag shachar/X.Y.Z <sha> </dev/null
git -C <src> push origin refs/tags/shachar/X.Y.Z
```

Wait for `release.yml`, verify assets (`gh release view
shachar/X.Y.Z --repo <owner/name>`), install with checksum + `shachar init
--user --yes` + `shachar --repo <src> verify` + `shachar verify --user`. The
binary is shared per host, so confirm re-exec of **every** local conductor:
the PID in each local repo's `<effective_state_dir>/loop.lock`
(`/proc/<pid>/exe --version`); then clear waiting runs on every instance.

</workflow>

<outputs>

## Periodic drain status updates (every 10m)

Every 10 minutes, per instance, run `shachar --repo <root> drain status` (per
[`shachar-drain-status`](./shachar-drain-status.md); never recompute counts
from `bd`) and `shachar --repo <root> status`; per host in subscription mode,
read `~/.shachar/usage.json` (`usage_snapshot` from `shachar --repo <root>
config --paths`; `shachar status` and the hub report role only, not amounts).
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
- **Usage amounts (always include per host):** from `~/.shachar/usage.json`,
  report each `rotations[].members[]` entry's `accountId`, `status`
  (`fresh`/`stale`/`unavailable`), and `fiveHour.usedPercent` /
  `sevenDay.usedPercent` (plus reset time if high/throttled), and any
  `antigravity.buckets` (`remainingFraction` as `%` remaining/used). If
  `shachar status` shows `billing: api`, note `billing: api`; if
  `usage.json` is missing or unreadable, report that explicitly.

## Hand-off summaries

After each wake, per instance: active pane count, what unblocked/merged,
deploy subagent status, and anything waiting on the human.

</outputs>

<stop-conditions>

- **Do NOT auto-file bug beads** for recurring gate failures or systemic
  friction; summarize it in **1 line** for the owner and ask whether to
  **delete or relax the gate**.
- A clean branch reset is capped at 1; then escalate with the root cause.
  Escalate only true product/scope forks to the human.

</stop-conditions>
