## ADDED Requirements

### Requirement: Worker environment variable contract (`LOTAN_*`) and scrubbing baseline
Worker panes SHALL receive canonical `LOTAN_*` environment variables (run/repo/spawn/journal/nonce/persona/budget/stealth/OTLP/git/headless/PR) and `{grants}` text naming `lotan ask` and `$LOTAN_REPO`. During Expand, workers SHALL dual-export legacy `TEVEL_SCHEDULER_*`/`SHACHAR_*` equivalents and scrub baseline SHALL keep both `LOTAN_CA_BUNDLE` and `SHACHAR_CA_BUNDLE`; in Contract, legacy names SHALL be removed.

#### Scenario: Expand-phase worker exports both `LOTAN_RUN` and `TEVEL_SCHEDULER_RUN`
- **WHEN** an Expand-phase scheduler launches a worker pane for run `r1`
- **THEN** the worker child environment contains both `LOTAN_RUN=r1` and `TEVEL_SCHEDULER_RUN=r1`

#### Scenario: Contract-phase worker exports only `LOTAN_*`
- **WHEN** a Contract-phase scheduler launches a worker pane for run `r1`
- **THEN** the worker child environment contains `LOTAN_RUN=r1` and does NOT set `TEVEL_SCHEDULER_RUN` or any `SHACHAR_*` variable

### Requirement: Multiplexer labels, worktree sweep namespaces, and OS runtime wrappers
Canonical runtime identifiers SHALL be `hc` labels `lotan.{fleet,bead,attention,tab_name,tab_seq,close_on_exit}`, `tmux` options `@lotan_{title,fresh}`, worktree sweep `refs/lotan/reaped/` / `.lotan-sweep-` / `lotan-worktree-sweep-commented`, systemd scope `lotan-worker-*`, desktop notifications `"lotan: "` / `--app-name=lotan`, and Seatbelt `lotan-sandbox-*.sb`. Expand SHALL dual-read legacy `shachar`/`tevel` mux and sweep entries; Contract SHALL remove legacy fallbacks.

#### Scenario: Expand-phase `herdr-core` keeps adopting a live `shachar.fleet` home terminal
- **WHEN** a home terminal carries `shachar.fleet=main` during Expand
- **THEN** `lotan` discovers the fleet, adopts existing `shachar.bead` workers, and labels new workers consistently until the home terminal is relabeled `lotan.fleet=main`
