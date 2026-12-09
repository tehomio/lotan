# Contributing to Lotan (`shachar`)

`tehomio/lotan` is the source repository for the `shachar` dispatch scheduler, `shachar-server` hub, and core agent asset suite (`.shachar/` and `.beads/formulas/`).

## Prerequisites

Install [mise](https://mise.jdx.dev/) and run:

```sh
mise trust
mise install
```

All tool versions are pinned in `mise.toml` and `mise.lock`.

## Development Workflow

1. Branch off `main` (direct pushes to `main` are blocked by repository rulesets).
2. Run `mise run go:generate` before building or testing directly with `go` (all `mise run go:*` tasks run it automatically).
3. Verify your change locally before opening a pull request:

```sh
mise run go:format
mise run go:lint
mise run go:test
mise run go:adapters:check
mise run go:skills:lint
mise run go:personas:lint
mise run hubui:test
```

For concurrency changes, also run `mise run go:test:race`. For release-build or packaging changes, run `mise run go:repro`.

## Generated Artifacts

Never commit generated artifacts:
- `internal/payload/payload.tar.gz`
- `internal/hubpb/*.pb.go`
- `internal/hubui/dist/`
- `.shachar/harness/pi/extensions/lotan/index.js`
- `.shachar/harness/gemini/plugins/lotan/index.cjs`

Generated harness adapters under `.agents/` and `.shachar/agy-agents/` are checked in and kept in sync via `mise run go:adapters:render`.
