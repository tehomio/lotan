# Scheduler: Run Ownership (part 2)

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler-focus-ownership-1.md) · [Overview](./scheduler.md) · [Next →](./scheduler.md)

## Run ownership

A repository has one fleet, and it owns every run on the board. A run is the
fleet's because it is on the board, not because of a name: no run is stamped with
a domain, and no tab name decides ownership. Admission, which beads the fleet may
pick up, is the [drain list](./scheduler-drains.md); ownership, which runs the
fleet may act on, is a separate question and has the same answer for all of them.

Every phase that can *mutate* a run — reconcile, revive, PR/CI refresh,
completion, reap, retitle, refresh and the [dead-worker
phase](scheduler-safety-resources-1.md#dead-workers) — therefore acts on every
run on the board, including one that a hand-started `shachar` or an earlier
release journalled with a domain: that stamp is ignored. The **spawn** filter
checks a bead against the same full board, so a bead that already has a run is
rejected as "already has a run" instead of being claimed a second time.

With one fleet there is no run it cannot claim, so a tick reports no foreign and
no unattributed runs: `report.foreign_runs`, `report.foreign_panes` and
`report.unattributed_runs` stay in the tick document as empty lists. Two
`shachar` loops pointed at one repository and one state directory would both own
every run and race each other's spawn and reap phases, so start one loop per
repository (see [`scheduler.md`](./scheduler.md)).

`shachar adopt --pane <id>` journals the adoption and stamps no domain; it takes
the run from the pane's title, or from `--run`. `shachar release --run <bead>`
hands a run back.

A run whose pane sits outside the fleet's worker tabs while its worker runs is
kept (with no worker tabs left, only a pane in a worker-named tab is), and reported
as one tick error per run per tick until the pane moves or its worker exits (see
[Adopt and revive](scheduler-pane-state-1.md#adopt-and-revive)). Recover it by
hand with `shachar adopt --pane <id>` or `shachar release --run <bead>`.

A pause is fleet-wide for the same reason: `shachar pause` stops admission for the
one fleet, and a pause an earlier binary scoped to a domain is honoured as a
fleet-wide pause until it is cleared (see [Pause](./scheduler-pause.md)).
