# Testing Gotchas

- Run `mise run go:generate` before bare `go test` or `go build` in a fresh
  checkout (`payload.tar.gz`, `internal/hubpb/*.pb.go`, and `internal/hubui/dist`
  are generated and gitignored).
- `mise run go:test` passes `-count=1` because guard tests read repo-root
  runtime inputs (such as `docs/scheduler.md`) outside Go's package cache.
- Inside a scheduler pane, `mise run harness-telemetry:test` fails three
  `reviewer-routing` tests: the inherited `TEVEL_SCHEDULER_JOURNAL` and
  `TEVEL_SCHEDULER_SPAWN` change pane-provider detection. Run it under
  `env -u TEVEL_SCHEDULER_JOURNAL -u TEVEL_SCHEDULER_SPAWN`.
- Keep test fakes in `fake*.go` files referenced only by `_test.go`.
- A fresh test `HOME` resolves the private root to `~/.lotan`; only an
  existing `~/.shachar` (with no `~/.lotan`) selects the legacy root. Place
  home fixtures via `layout.PrivateRoot` or `config.ServerConfigPath(home)`,
  not a literal `~/.shachar`, or a layout-created `~/.lotan` silently hides them.
- `tmux list-panes` fixtures for `internal/tmux` carry 12 fields: the
  `@lotan_fresh`/`@lotan_title` pair, then the legacy
  `@shachar_fresh`/`@shachar_title` pair, then `pane_title` last.
