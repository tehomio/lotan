# Testing Gotchas

- Run `mise run go:generate` before bare `go test` or `go build` in a fresh
  checkout (`payload.tar.gz`, `internal/hubpb/*.pb.go`, and `internal/hubui/dist`
  are generated and gitignored).
- `mise run go:test` passes `-count=1` because guard tests read repo-root
  runtime inputs (such as `docs/scheduler.md`) outside Go's package cache.
- Inside a scheduler pane, `mise run harness-telemetry:test` fails three
  `reviewer-routing` tests: the inherited `LOTAN_JOURNAL` and
  `LOTAN_SPAWN` change pane-provider detection. Run it under
  `env -u LOTAN_JOURNAL -u LOTAN_SPAWN`.
- Keep test fakes in `fake*.go` files referenced only by `_test.go`.
- A fresh test `HOME` resolves the private root to `~/.lotan`. Place home
  fixtures via `layout.PrivateRoot` or `config.ServerConfigPath(home)`, not a
  literal `~/.lotan`, or a layout-created `~/.lotan` silently hides them.
- `tmux list-panes` fixtures for `internal/tmux` carry 12 fields: the
  `@lotan_fresh`/`@lotan_title` pair, then the legacy
  `@shachar_fresh`/`@shachar_title` pair, then `pane_title` last.
- A new hub HTTP route, hub RPC, top-level CLI command, built-in supervisor
  plugin or top-level `Config` key fails `go test ./internal/itaudit` (and
  `go run ./internal/itaudit -repo-root .`) until it has an entry in
  `internal/itaudit/manifests.go`; removing one fails until its stale entry
  goes too.
- `lotan-server` reads and claims shared-tracker beads through
  `internal/doltbeads` (MySQL wire), never `bd`, so the bd shim cannot feed
  hub dispatch or the hub drain API. Hub scenarios use the loopback
  `DoltServer` in `internal/itest/seam_hub_dolt_test.go`; it answers only
  doltbeads' SQL, so new doltbeads SQL needs a matching case there.
- A loop's hub client pushes `RepoState` when its session starts, then only
  every 10s (`hubclient.DefaultRefreshInterval`). To see a journal change on
  the hub quickly, a scenario creates it before the loop connects (see
  `startHubConductor`). Live reads such as `pane-digests` relay at once.
- Tier-2 live journeys (`internal/itest/live`): `bwrap` mounts an empty tmpfs
  over `/tmp`, so a binary the sandboxed agent or lotan's proxy bridge must
  exec has to live outside it (`TestMain` builds into the user cache dir).
  `lotan-server` dials Dolt as `LOTAN_SERVER_DOLT_USER` (empty by default), and
  a stock `dolt sql-server` accepts only `root`. The `time.Sleep` ban covers
  that directory too, so its `WaitFor` polls with `time.After`.
