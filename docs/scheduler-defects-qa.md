# Scheduler: Escaped defects, QA and rollback

> Operator reference for the closed-loop QA and escaped-defect surface
> (OpenSpec change `closed-loop-qa-escaped-defects`). The hub side is described in
> [`scheduler-web.md`](./scheduler-web.md) and the flow's design in
> [`ARCHITECTURE.md`](../ARCHITECTURE.md); this page is the CLI and the host
> rollback a person drives.

[Overview](./scheduler.md)

Three pieces close the loop between a defect that escaped to a running system and
the change that caused it:

- **Defects.** A hub (or, standalone, `lotan supervisor run`) ingests vendor
  alerts and error reports, deduplicates them by fingerprint into one *defect*,
  files a forward-fix `bug` bead, and runs an escape *retro* once it is fixed.
  When the defect's deploy maps to the epic that shipped it, the bead carries a
  non-blocking `caused-by` edge to that epic and `metadata.defect_origin` (see
  [Originating-epic attribution](#originating-epic-attribution)).
- **Soak and rollback.** After a deploy the hub verifies and soaks the new
  commit; a failed check runs the trusted adapter's `rollback_command` and holds
  further deploys. Lotan never reverts `main`: the fix always moves forward.
- **Host self-rollback.** `lotan update` snapshots what it is about to replace,
  health-checks (and optionally soaks) the new binary, and restores the snapshot
  and pins the bad version if that fails.

`lotan defect` and `lotan rollback` are the operator's window on all three.

## Originating-epic attribution

When a defect is recorded (or a held one is about to be filed), the flow
correlates it with the epic that shipped the broken code. The deploy signal is
the commit the event's `deploy_sha` names, the soak it collapsed onto, the
reverted commit for an inbound `git revert`, or—when an event names no deploy
and matches no active soak—the repository's currently running deploy (active
soaking/verifying soak, else the latest healthy soak). Sources are tried in
order, and each must agree on a single epic:

1. the deploy bead the matched or currently running soak recorded
   (`deploy_bead_id`);
2. a deploy bead whose `supervisor_deploy_approval` attestation names the
   commit;
3. the bead ids in the deployed merge commit's subject: a `<prefix>-<id>`
   token, a conventional-commit scope such as `feat(lgw5)` under the tracker's
   id prefix, or the `epic/<id>` branch of `Merge pull request #N from ...`;
4. the event's `release_version` (an inline commit SHA or a git tag resolved in
   the repository) and its stack-frame file history (the latest commit touching
   the failing file).

Each candidate is read back from the tracker and walked up its parents to an
epic, so Lotan never guesses from text alone. Candidates that disagree, or that
the tracker does not hold, count as no match. A match records
`origin_epic` (and the work bead the merge subject named, when there is one),
`origin_commit` and `origin_confidence: "correlated"` on the defect, and the
forward-fix bead gets a non-blocking `caused-by` edge to the epic (or to the
originating bead when it has no epic) plus `metadata.defect_origin`.

A resolved commit that maps to no epic falls back to `origin_commit` with
`origin_confidence: "legacy-unattributed"` and the `legacy-unattributed` label,
and the bead has no `caused-by` edge. When none of the sources above yields a
commit (for example, a deployless event in a repository with no soak rows and no
matching release or stack-frame history), the flow records the repository's
default-branch `HEAD` solely as `origin_commit` with `legacy-unattributed`—it
never attributes `caused-by` or `correlated` from `HEAD`, because default-branch
`HEAD` is not proven to be the running deploy—leaving the escape retro to
confirm the epic. When the origin lookup itself fails (for example, the tracker
or mirror is unreachable, or the soak list cannot be read), the flow does not
apply `legacy-unattributed` or the `HEAD` fallback; it still files the bead
without `metadata.defect_origin` and leaves attribution unset. Each later tick
retries the attribution of filed, unresolved defects whose attribution is still
unset. When a later pass attributes a defect whose bead is already filed, it
updates that bead the way filing would have: the `caused-by` edge for a
`correlated` origin, `metadata.defect_origin`, and the `legacy-unattributed`
label only for the legacy fallback. If the bead cannot be updated, the defect
row stays unattributed and the next tick retries both, so the bead and the
escape retro see the same origin. A defect a breaker held back (for
example, by the open-defects cap) is retried the same way when it fires again or
its bead is finally filed. That later pass uses only the context the defect
first fired in: its first firing event's `soak_id`, `deploy_sha`,
`release_version` and stack frames, and for an event naming neither a soak nor a
deploy commit, the deploy running at its first sighting (the newest soak
started by then). A soak named by that `soak_id` or `deploy_sha` supplies its
deploy bead whenever the soak started. A later deploy (including the one
shipping its fix), a later event's `deploy_sha`, and default-branch `HEAD`
never supply the origin: when that first context cannot be established (its
first event row has been pruned, its named soak is no longer listed, or the
deploy running then has since been rolled back and the event carries no
release or stack frames), the attribution stays unset. Once its bead is filed,
a later pass ignores stack frames: a file's latest commit may by then be the fix
itself. Attribution never stops a defect bead from being filed.

The escape retro (`lotan defect retro`) confirms or corrects the origin. Its
`origin_epic`, `origin_bead`, `origin_commit` and `origin_confidence` are written
back to the defect (`hub_defects.origin_*`). The primary forward-fix bead then
gets the `caused-by` edge and an updated `metadata.defect_origin`, and the
`legacy-unattributed` label is added or removed to match. A retro that corrects
the origin to `legacy-unattributed` clears the defect's `origin_epic` and
`origin_bead`, so a wrong correlated epic does not linger; an existing
`caused-by` edge on the bead is left as is.

## `lotan defect`

```
lotan [options] defect list   (--hub-repo R | --local) [--status S] [--origin-epic E] [--limit N] [--json]
lotan [options] defect show   (--hub-repo R | --local) [--json] DEFECT_ID
lotan [options] defect ingest --source S [--hub-repo R] [--file PATH|-] [--json]
lotan [options] defect retro  --hub-repo R [--file PATH|-] [--json] DEFECT_ID
lotan [options] defect resume --hub-repo R [--json]
```

Every verb is a thin client of the hub's defect API: it reads `[server] address`
and the admin token the way the `supervisor bead|pr|deploy` actions do, and the
hub owns the tracker, redaction, breakers and audit. The one exception is
`list` and `show` with `--local`, which read this repository's standalone store,
`~/.lotan/repos/<key>/defects.sqlite`, the store `lotan supervisor run` fills
when `[supervisor.defects] enabled = true`. A store that was never created reads
as empty, and reading never creates it. `ingest`, `retro` and `resume` need a hub
(`--local` with them is a usage error).

| Verb | Hub request | What it does |
| --- | --- | --- |
| `list` | `GET /api/v1/repos/{repoId}/defects` | the repository's defects, newest first, with the breaker state (`--status` is one of `open`, `remediating`, `fixed`, `soaking`, `resolved`, `unreproducible`, `oscillating`, `suppressed`; `--limit` is 1..500, default 100) |
| `show` | `GET /api/v1/repos/{repoId}/defects/{defectId}` | one defect with its sanitized evidence, recent events and escape retros |
| `ingest` | `POST /api/v1/defects/ingest/{source}` | posts one vendor webhook payload (JSON, from `--file` or stdin, at most 1 MiB) through the named source's mapper. `--hub-repo` is optional: the source decides the repository, and a mismatch is reported and exits 1 |
| `retro` | `POST /api/v1/repos/{repoId}/defects/{defectId}/retro` | files a `lotan.defect.retro/v1` report: it records the retro, writes its confirmed origin back to the defect and its forward-fix bead (`caused-by` edge and `metadata.defect_origin`), files deduplicated sibling beads within the open-defect cap and, for a Tier-2 eligible escape, one human-gated guardrail bead |
| `resume` | `POST /api/v1/repos/{repoId}/defects/resume` | clears a storm pause and a failed-rollback halt (human only: an admin token, never a supervisor's) |

Incoming payloads are redacted on the hub before anything is stored, and the text
the CLI prints is scrubbed of terminal control sequences.

### JSON: `lotan.defect.cli/v1`

Every document opens with `schema`, `command` (the verb), `target` (`hub` or
`local`) and `hub_repo` (the hub repository id, or for `--local` the repository's
home key). The rest is per verb:

| Verb | Fields |
| --- | --- |
| `list` | `breaker` (hub only: `storm_paused`, `storm_paused_at`, `halted`, `halt_reason`, `auto_drains`, `max_open_defects`), `defects[]` |
| `show` | `defect`, `events[]`, `retros[]` |
| `ingest` | `source`, `received`, `recorded`, `correlated`, `wakes`, `defects[]` (`defect_id`, `fingerprint`, `status`, `bead_id`, `correlated`) |
| `retro` | `retro_id`, `defect_id`, `siblings_found`, `siblings_filed`, `sibling_beads[]`, `tier2_eligible`, `tier2_reason`, `tier2_bead_id` |
| `resume` | `breaker` |

A defect (`defects[]`, `defect`) has `defect_id`, `fingerprint`, `source_kind`,
`service`, `severity` (`p0`..`p4`), `status`, `title`, `bead_id`, `soak_id`,
`deploy_sha`, `fix_pr_number`, `fix_deploy_sha`, `fix_attempts`,
`recurrence_count`, `occurrence_count`, `origin` (`epic`, `bead`, `commit`,
`confidence`), `escape_class`, `first_seen_at`, `last_seen_at`, `resolved_at`,
and, in `show` only, `evidence` (`lotan.defect.evidence/v1`).

Exit status: `0` done, `1` the hub refused or could not serve the request (its
error document is on stdout with `--json`, its reason on stderr), `2` a usage or
I/O error.

## `lotan rollback`

```
lotan [options] rollback status     (--host | --hub-repo R [--adapter A]) [--json]
lotan [options] rollback list       (--host | --hub-repo R [--adapter A]) [--limit N] [--json]
lotan [options] rollback apply      --host [--snapshot ID] [--reason TEXT] [--json]
lotan [options] rollback apply      --hub-repo R [--adapter A | --soak-id ID] [--previous-sha SHA] [--reason TEXT] [--json]
lotan [options] rollback clear-hold (--host | --hub-repo R [--reason TEXT]) [--json]
```

Exactly one of `--host` and `--hub-repo` names what the command acts on.

### Host (`--host`)

The host keeps its rollback state under `$XDG_STATE_HOME/lotan/rollback/`
(else `~/.local/state/lotan/rollback/`):

- `snapshots/<UTC-timestamp>-<version>/`: a `0700` directory per snapshot with the
  prior `lotan` (and `lotan-server` beside it, when present), the reconcile
  records under `reconciled/`, and a `manifest.json` (`lotan.rollback.snapshot/v1`)
  of SHA-256 digests.
- `hold.json` (`lotan.rollback.hold/v1`): the bad-version hold a rollback writes.
  `update` and the release watch refuse any release at or below `blocked_version`,
  and any release at all while `failed_rollback` is true.

`status` reports the hold and the newest snapshot, `list` the snapshots newest
first. `apply` restores a snapshot (`--snapshot`, default the newest): it
verifies the digests, atomically replaces `lotan-server` and then `lotan`, runs
the restored binary's `update --assets-only --user` so the reconcile records
return to the restored version, health-checks it, and pins the running version in
`hold.json`. A running loop with `[reload] enabled` re-execs onto the restored
binary at its next service boundary. If the restore does not verify, the hold is
written with `failed_rollback = true`, which halts every update until a person
has recovered the host and run `clear-hold`. `clear-hold` removes `hold.json`;
nothing is restored or reinstalled by it.

### Hub (`--hub-repo`)

`status` reads the repository's release-train holds (`deploy_hold`,
`release_hold`, `hold_reason`) and its newest deploy soak, and `list` its soaks,
newest first (`GET .../soaks`). `--adapter` narrows both to one deploy adapter.

`apply` is `POST /api/v1/repos/{repoId}/rollback`. It runs the adapter's trusted
`rollback_command` at the soak's previous commit (`--previous-sha` supplies it
when the soak recorded none), re-runs `verify_command`, sets `deploy_hold` and
`release_hold`, and hands a forward-fix defect to the defects flow. With
`--adapter A` the CLI picks that adapter's newest soak that is not already
`rolled_back`; `--soak-id` names one outright (the two are mutually exclusive); with
neither, the hub picks the repository's newest soak. A failed rollback exits `1`
and leaves the holds set. While an admin owns the release (`lotan release owner`), a
supervisor token is refused `409 release-owned-by-other` and nothing runs; a
non-owner admin's rollback proceeds with a `release-owned-by:<name>` warning.
The hub's own rollback of a failed soak is not gated by the owner, and runs
only for the current Ring 1 promotion while it is `soaking` or `deploying` and
its own linked deploy soak is still running (with no fallback to another soak).
A late `failed` report on an already-healthy, frozen, or superseded promotion
sets `release_hold`, freezes queued plans, and wakes a person without changing
what is deployed; use `POST /rollback` (with its owner check) if a rollback is
wanted.

`clear-hold` lifts both holds through the release-train holds route (human only)
once the forward fix is deployed. It does not resume a paused defect flow: use
`lotan defect resume` for that.

### JSON: `lotan.rollback/v1`

Every document opens with `schema`, `command`, `target` (`host` or `hub`) and, for
a hub, `hub_repo` and `adapter`.

| Verb | Host fields | Hub fields |
| --- | --- | --- |
| `status` | `held`, `hold`, `latest_snapshot`, `snapshots` | `deploy_hold`, `release_hold`, `hold_reason`, `latest_soak`, `soaks` |
| `list` | `snapshots[]` (`snapshot_id`, `version`, `created_at`, `exe_path`, `server_path`) | `soaks[]` (`soak_id`, `adapter`, `deploy_bead_id`, `deploy_sha`, `previous_sha`, `status`, `error_count`, `error_threshold`, `started_at`, `soak_ends_at`, `completed_at`, `rollback_reason`) |
| `apply` | `snapshot_id`, `restored_version`, `blocked_version`, `exe`, `server`, `rolled_back`, `assets_reset`, `health_ok`, `failed_rollback`, `hold_written`, `error` | `soak`, `rolled_back`, `rollback_exit_code`, `verify_exit_code` |
| `clear-hold` | `cleared`, `hold` (the hold removed) | `cleared`, `deploy_hold`, `release_hold` |

A host `hold` has `blocked_version`, `restored_version`, `snapshot_id`, `reason`,
`failed_rollback`, `defect_bead` and `set_at`.

Exit status: `0` done, `1` the rollback did not complete or the hub refused it
(a failed host `apply` still prints its document with `--json`), `2` a usage or
I/O error.

## `lotan update`: snapshot, health gate and soak

`lotan update` captures a snapshot (as above) immediately before it renames any
binary, then, after the new binary has reconciled the assets, probes it: the
version it reports must be the release just installed, and (for `update --user`,
the scope that reconciles the user assets) `verify --user` must pass. A repo-scope
`update` skips the `verify --user` probe, since it never touches those assets. A
failing probe restores the snapshot, resets the reconcile records and
holds the failed version, exactly as `rollback apply --host` does.

Two local-only `[update]` keys tune this (refused in a committed
`.agents/lotan.toml`, like the rest of the table):

| Key | Range | Default | Meaning |
| --- | --- | --- | --- |
| `soak_seconds` | `0..1800` | `0` | keep probing the swapped binary for this long before accepting it; `0` is one immediate probe |
| `rollback_keep_snapshots` | `1..10` | `3` | how many snapshots to retain; older ones are pruned |

`update` then refreshes the installed OS service units (`lotan service refresh`,
see [scheduler-drains.md](scheduler-drains.md#registry-services-and-up--down)) as
a non-fatal step: a refresh that cannot run is reported in `service_warnings` and
never rolls the swap back.

`update --json` adds `snapshot_id` (the snapshot captured before the swap) and
`rolled_back` to its document, and `rollback_error` when the restore itself
failed. A rolled-back update reports `"swapped": false, "rolled_back": true` on
stdout (with `--json`) and the failed probe on stderr, and exits `2`; when
`rollback_error` is set the host is held (`failed_rollback`), so check
`lotan rollback status --host`.

## Related configuration

- `[supervisor.defects]` (local-only, default disabled): the standalone flow's
  poll interval, retention, drain mode and circuit-breaker caps. `lotan supervisor
  defects [--json]` prints the effective values (`lotan.supervisor.defects/v1`).
- `--supervisor-config` for `lotan-server`: `[flows.defects]`, `[defects]`,
  `[defects.webhooks.<name>]` and the `[deploy.adapters.<name>]` keys
  `verify_command`, `rollback_command`, `soak_window` and `soak_error_threshold`;
  see [`scheduler-web.md`](./scheduler-web.md).
- `[qa]` in `.agents/lifecycle.toml`: the data-only verification contract the
  `qa-breaker` persona's `lotan-qa-verify` gate reads (`lotan status` prints it
  resolved). It is executed only inside worker sandboxes, never by `lotan` or the
  server.

## QA probe isolation

Adversarial QA probes run through `python3 .lotan/scripts/qa_probe.py -- <command> [args...]`,
which enforces three layers of isolation so a probe can never reach the live
scheduler, drop a hub lease, or wipe the host's shared Go build cache:

1. **Scrubbed scratch environment:** `qa_probe.py` strips every inherited
   `LOTAN_*`, `BEADS_*`, `DOLT_*`, `SHACHAR_*`, `TEVEL_SCHEDULER_*`,
   `HERDR_*`, `HC_*`, `ZELLIJ*`, and `TMUX*` variable, creates a temporary
   `$TMPDIR/lotan-qa-XXXXXX` root with dedicated `HOME`, `XDG_*_HOME`,
   `XDG_RUNTIME_DIR`, `TMPDIR`, `LOTAN_STATE_DIR`, `GOCACHE`, and `GOBIN`
   directories (removed on exit, including on `SIGTERM`), sets
   `GOTELEMETRY=off`, and exports `LOTAN_QA_PROBE=1`. `GOMODCACHE` stays shared
   with the host so offline probes do not re-download modules; probes must never
   run `go clean -modcache`.
2. **Probe mutating-verb guard:** whenever `$LOTAN_QA_PROBE` is set, `lotan`
   refuses mutating subcommands (`release`, `blocked`, `ask`, `drain`, `disk`,
   `update`, and other state-mutating verbs) fail-closed with exit code `2`
   before opening any config, store, or telemetry pipeline. `lotan devops` is
   refused only for `devops record --store` / `--push`, and `lotan supervisor` only
   outside `supervisor plugins` and `supervisor devops`, so `devops check`,
   `status --local`, `report` and `supervisor devops|plugins --json` stay probe-able.
3. **Live-agent `lotan release` guard:** `lotan release` without `--run` refuses
   to release a run whose worker has not exited (`!WorkerExited()`) and is still
   alive—either because its recorded `WorkerPID` exists or because the caller
   presents the run's matching `$LOTAN_SPAWN` token (covering pid-namespaced
   sandboxes where host `WorkerPID` returns `ESRCH`)—unless the run is at its
   own terminal step (terminal lifecycle or `<workflow>.end` phase, with a
   matching `$LOTAN_SPAWN` token when the run carries one). Operators releasing
   a live run explicitly pass `--run <id>`.
