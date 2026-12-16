# Scheduler CLI Reference

Run `lotan --help` or `lotan <subcommand> --help` for authoritative flags.
Full documentation lives in [docs/scheduler.md](../../../docs/scheduler.md).

Common commands:

- `lotan status` / `lotan --json status` — fleet, queue, and lifecycle state.
- `lotan drain list|add|remove|status|allow` — manage the scheduler drain list.
- `lotan tick` / `lotan loop` — run one scheduling pass or the continuous loop.
- `lotan init` / `lotan verify` / `lotan update` — manage installed assets and binary updates.
- `lotan skill audit|test`, `lotan persona audit|test` and `lotan context lint|audit|test` — validate owned skills, personas and agent context (offline, cwd-relative; exit 0 clean, 1 findings, 2 usage/refusal).
- `lotan standards status|check` — research-source freshness and cross-suite citation integrity (offline).
- `lotan bench init|validate|plan|run|report|compare|snapshot` — agentic benchmark suite over `.agents/benchmarks/golden/` (cwd-relative; `run` refuses with exit 2 without `--approve-model-run`; exit 0 clean/`keep`, 1 invalid dataset or `reject`/`revise`/`run-more`, 2 usage/refusal).
- `lotan supervisor renovate [--json]` — the effective `[supervisor.renovate]` settings (read-only, creates nothing). Inside a checkout (or with `--repo`/`--config`) it is repo-scoped (`scope: "repo"`, layered, with `repo_root`); outside git it is user-global (`scope: "user"`, `repo_root: ""`). `--json` emits `lotan.supervisor.renovate/v1` with `enabled`, `active` (the gate the supervisor reads), `state_file`, `poll_interval_minutes`, `auto_merge_majors`, `merge_method`, `max_fix_attempts`, `authors` and `labels`; exit 0, or 2 on invalid config or a committed-layer `[supervisor]` key.
