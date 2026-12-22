# AGENTS.md

`svcctl` is the operator CLI for the Acme sync service: it pushes local config to the service and reports drift.

## Repository Layout

- `cmd/svcctl/` — CLI entrypoint and subcommand wiring.
- `internal/sync/` — config diffing and the push client.
- `internal/report/` — drift report rendering.
- `.agents/docs/` — curated agent docs, indexed in [.agents/docs/README.md](.agents/docs/README.md).

## Key Commands

```sh
mise run go:test        # run the Go test suite (-count=1)
mise run go:lint        # gofmt -l, go vet, golangci-lint
mise run go:format      # gofmt -w .
mise run docs:check     # verify doc links and the context budget
```

## Conventions

- Never commit generated files (`*.pb.go`, `dist/`).
- Keep test fakes in `fake*.go` files referenced only by `_test.go`.
