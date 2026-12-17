# Scheduler CLI Reference

Run `lotan --help` or `lotan <subcommand> --help` for authoritative flags.
Full documentation lives in [docs/scheduler.md](../../../docs/scheduler.md).

Common commands:

- `lotan status` / `lotan --json status` — fleet, queue, and lifecycle state.
- `lotan drain list|add|remove|status|allow` — manage the scheduler drain list.
- `lotan drain start [TARGET|--all]`, `lotan drain stop|restart [TARGET|--all] [--force]`, `lotan drain logs [TARGET] [--lines N] [-f]` — detached drain daemon (`lotan serve` under `setsid`, or the installed OS service); target is a path, alias, `owner/repo` or unique basename, default the cwd repository; `--repo` plus a positional target exits 2.
- `lotan repo list|register|unregister|alias|autostart` — the `~/.lotan/repos.json` registry that `--repo` targets resolve against.
- `lotan service install [TARGET...|--all] [--no-start]`, `lotan service uninstall [TARGET...|--all]`, `lotan service status [--json]` — native `systemd --user` / LaunchAgent drain units; `drain start|stop|restart` delegate to them once installed.
- `lotan up [TARGET...|--all] [--no-supervisor]` / `lotan down [TARGET...|--all] [--supervisor] [--force]` — ensure or stop the supervisor pane and the drain daemons together.
- `lotan supervisor start [--id ID] [--new] [--json]`, `lotan supervisor stop [--id ID|--all] [--json]`, `lotan supervisor status [--json]`, `lotan supervisor attach [--id ID]` — the singleton interactive supervisor pane configured by local-only `[supervisor] command` (refused for `headless`).
- `lotan tick` / `lotan loop` — run one scheduling pass or the continuous loop.
- `lotan init` / `lotan verify` / `lotan update` — manage installed assets and binary updates.
- `lotan skill audit|test`, `lotan persona audit|test` and `lotan context lint|audit|test` — validate owned skills, personas and agent context (offline, cwd-relative; exit 0 clean, 1 findings, 2 usage/refusal).
- `lotan standards status|check` — research-source freshness and cross-suite citation integrity (offline).
- `lotan bench init|validate|plan|run|report|compare|snapshot` — agentic benchmark suite over `.agents/benchmarks/golden/` (cwd-relative; `run` refuses with exit 2 without `--approve-model-run`; exit 0 clean/`keep`, 1 invalid dataset or `reject`/`revise`/`run-more`, 2 usage/refusal).
- `lotan supervisor heartbeat [--id ID] [--status TEXT] [--machine MACHINE] [--terminal ID] [--client-id ID] [--offline]` — publish a supervisor liveness heartbeat to the hub (only when `[server] enabled = true`) and to the same-host registry `~/.lotan/supervisor/registry.json`, which is kept even with the hub off; `--offline` deregisters. On `herdr-core` it stamps `lotan.supervisor` on the pane.
- `lotan supervisor alerts [--json]` — read-only effective `[supervisor.alerts]` config (`lotan.supervisor.alerts/v1`; repo scope inside a repository, user scope outside; creates no files). Exit 0, or 2 for invalid or committed-layer-refused config.
- `lotan supervisor renovate [--json]` — the effective `[supervisor.renovate]` settings (read-only, creates nothing). Inside a checkout (or with `--repo`/`--config`) it is repo-scoped (`scope: "repo"`, layered, with `repo_root`); outside git it is user-global (`scope: "user"`, `repo_root: ""`). `--json` emits `lotan.supervisor.renovate/v1` with `enabled`, `active` (the gate the supervisor reads), `state_file`, `poll_interval_minutes`, `auto_merge_majors`, `merge_method`, `max_fix_attempts`, `authors` and `labels`; exit 0, or 2 on invalid config or a committed-layer `[supervisor]` key.
