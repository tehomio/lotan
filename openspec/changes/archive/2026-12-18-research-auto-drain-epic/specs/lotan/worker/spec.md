# lotan/worker Specification Delta

## ADDED Requirements

### Requirement: Dispatched Research auto-drains published epics on completion

When a dispatched Research run ends with folded `worker.phase` `research.end` carrying `outcome=published`, non-empty `epic=<id>`, and `drain=yes`, the host scheduler SHALL enroll that epic under host `focus.lock` (`set_by: "research"`, `note: "research:<change>"` or `"research"`) using safe idempotent rules before reaping and spawning. Warning skips or errors SHALL report best-effort tick errors without blocking completion or reaping, and `[worker.sandbox]` SHALL stay unchanged.

#### Scenario: Handed back without publish auto-drain
- **WHEN** a Research pane exits after handing back the goal bead with `research.end` carrying `outcome=abandoned`, `drain=no`, no `epic`, or no `research.end` report
- **THEN** the run is marked done and reaped in that tick, and no `focus.set` event is journaled

#### Scenario: Published Research run enrolls its epic on the host scheduler
- **WHEN** a scheduler-dispatched Research pane reports `worker.phase` `research.end` with detail `bead=G outcome=published epic=E change=my-change drain=yes`, hands back goal bead G, and exits, and E has unfinished non-epic child beads
- **THEN** the tick marks the run done, journals `focus.set{epic:E, mode:add, set_by:"research", note:"research:my-change"}` under host `focus.lock`, reports a `research-drain-added` action, reaps the Research pane, and makes E available to spawn in that tick

#### Scenario: Enrollment failure warns without blocking completion or reaping
- **WHEN** a published Research run signals `outcome=published epic=E change=my-change drain=yes` and enrolling E fails (for example, tracker error or E is closed)
- **THEN** the tick records an error naming `lotan drain add E`, still records `run.bead_closed`, and still reaps the Research pane in that tick

#### Scenario: Already-drained epic with ceiling is preserved on dispatched amendment
- **WHEN** epic E is already an active drain with ceiling P1 and a dispatched Research amendment run completes with `outcome=published epic=E change=my-change drain=yes`
- **THEN** the scheduler journals no `focus.set` event, preserves E's P1 ceiling and allowances, reports a `research-drain-skipped` action, and reaps the Research pane
