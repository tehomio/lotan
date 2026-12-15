# Scheduler CLI Reference

Run `shachar --help` or `shachar <subcommand> --help` for authoritative flags.
Full documentation lives in [docs/scheduler.md](../../../docs/scheduler.md).

Common commands:

- `shachar status` / `shachar --json status` — fleet, queue, and lifecycle state.
- `shachar drain list|add|remove|status|allow` — manage the scheduler drain list.
- `shachar tick` / `shachar loop` — run one scheduling pass or the continuous loop.
- `shachar init` / `shachar verify` / `shachar update` — manage installed assets and binary updates.
- `shachar skill audit|test`, `shachar persona audit|test` and `shachar context lint|audit|test` — validate owned skills, personas and agent context (offline, cwd-relative; exit 0 clean, 1 findings, 2 usage/refusal).
- `shachar standards status|check` — research-source freshness and cross-suite citation integrity (offline).
- `lotan migrate-home [--apply|--rollback] [--json]` — move `~/.shachar` and the `$XDG_{CONFIG,STATE}_HOME/shachar` trees to their `lotan` names in one journaled transaction (preview by default; `--json` emits `lotan.migrate-home/v1`; exit 1 on a refusal such as a running loop or hub). Expand-only.
- `shachar bench init|validate|plan|run|report|compare|snapshot` — agentic benchmark suite over `.agents/benchmarks/golden/` (cwd-relative; `run` refuses with exit 2 without `--approve-model-run`; exit 0 clean/`keep`, 1 invalid dataset or `reject`/`revise`/`run-more`, 2 usage/refusal).
