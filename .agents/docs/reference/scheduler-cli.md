# Scheduler CLI Reference

Run `shachar --help` or `shachar <subcommand> --help` for authoritative flags.
Full documentation lives in [docs/scheduler.md](../../../docs/scheduler.md).

Common commands:

- `shachar status` / `shachar --json status` — fleet, queue, and lifecycle state.
- `shachar drain list|add|remove|status|allow` — manage the scheduler drain list.
- `shachar tick` / `shachar loop` — run one scheduling pass or the continuous loop.
- `shachar init` / `shachar verify` / `shachar update` — manage installed assets and binary updates.
- `shachar skill audit|test` and `shachar persona audit|test` — validate owned skills and personas.
