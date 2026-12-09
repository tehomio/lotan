# Testing Gotchas

- Run `mise run go:generate` before bare `go test` or `go build` in a fresh
  checkout (`payload.tar.gz`, `internal/hubpb/*.pb.go`, and `internal/hubui/dist`
  are generated and gitignored).
- `mise run go:test` passes `-count=1` because guard tests read repo-root
  runtime inputs (such as `docs/scheduler.md`) outside Go's package cache.
- Keep test fakes in `fake*.go` files referenced only by `_test.go`.
