# AGENTS.md

`tehomio/lotan` is the standalone source repository for the `lotan` dispatch scheduler, `lotan-server` hub, and core neutral agent asset suite.

## Repository Layout

- `go.mod`, `cmd/lotan/`, `cmd/lotan-server/` (the binaries, thin mains over `internal/cli` and `internal/hubcmd`), `internal/`, `proto/` — root Go module (`github.com/tehomio/lotan`).
  - `internal/hubpb/` — generated gRPC/HTTP protobuf code (gitignored, built by `go generate`).
  - `internal/hubui/` — embedded React hub UI (`web/` source; `dist/` gitignored, built by `go generate`).
  - `internal/payload/` — embedded `payload.tar.gz` archive (gitignored, built by `go generate`).
  - `internal/update/` — self-updater targeting `tehomio/lotan` (`v*` stable tags and the `shachar/*` bridge and nightly tags, both accepted).
- `.lotan/` — core neutral personas, skills, workflows, adapters, schemas, scripts, and the Lotan harness telemetry adapter (`.lotan/harness/lotan/`).
- `.beads/formulas/` — core `lotan-*.formula.toml` and `mol-lotan-*.formula.toml` workflow formulas.
- `docs/scheduler*.md` — scheduler reference documentation.
- `.agents/benchmarks/golden/` — golden `lotan bench` agentic benchmark dataset (see `docs/scheduler-bench.md`).
- `openspec/specs/lotan/` — capability specifications.

## Key Commands

All tool versions are pinned in `mise.toml` / `mise.lock`. Run from the repository root:

```sh
mise run go:generate          # build Lotan harness bundle, payload.tar.gz, hubpb, hubui/dist
mise run go:test              # run Go test suite (-count=1)
mise run go:test:race         # run Go test suite with -race
mise run go:test:it           # Tier-1 integration journeys (internal/itest, -race)
mise run go:test:it:live      # Tier-2 live integration journeys (internal/itest/live)
mise run go:it:audit          # integration-test traceability, drift and budget audit
mise run go:format            # gofmt -w .
mise run go:lint              # gofmt -l, native + darwin/arm64 go vet, golangci-lint
mise run go:adapters:render   # render generated harness adapters
mise run go:adapters:check    # verify generated harness adapters have no drift
mise run go:skills:lint       # audit and test owned skill/workflow corpus
mise run go:bench:validate    # validate the golden agentic benchmark dataset offline (lotan bench validate)
mise run go:context:lint      # audit and test the repository context surface (AGENTS.md, .agents/docs, budgets, pointers)
mise run go:standards:check   # check the embedded research catalog and skill/persona/context standards manifests
mise run go:specs:lint        # audit OpenSpec specs against the spec standards (lotan spec audit)
mise run go:personas:lint     # audit and test owned persona roster
mise run repo:lint            # pinned static lints: actionlint, shellcheck, yamllint, taplo, buf lint
mise run repo:hooks:install  # one-time: install the pre-commit hook (fast static checks on staged files)
mise run hubui:build          # type-check and build the hub dashboard (tsc --noEmit && vite build)
mise run hubui:verify         # verify the hub dashboard in Chromium: Playwright + axe-core, WCAG 2.2 AA (hubui:verify:setup installs the browser)
mise run hubui:test           # run hub dashboard vitest suite
mise run harness-telemetry:test # run Lotan harness telemetry tests
mise run go:repro             # rebuild-and-compare release reproducibility check
```

## Conventions & Testing Policy

- **Integration tests:** follow `docs/testing.md#integration-testing-policy`; register every journey via `itest.Register` with `SpecRefs` or an `Invariant`, never `time.Sleep`.
- **Behavior-driven testing:** Test observable behavior through public interfaces and native static validators; avoid testing prose, checked-in config inventories, or private internals.
- **Go conventions:** Keep test fakes in `fake*.go` (referenced only by `_test.go`); one package-doc block per package; run `mise run go:generate` before bare `go` commands in a fresh checkout.
- **Skill edits:** Any change under `.lotan/skills/` or `.lotan/workflows/` carries standing approval to run `lotan skill eval prepare --affected origin/main`, `run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 25`, then `score --plan <dir> --json`; it must pass before merge (no lint-only exemption). `origin/main` is the only `--affected` reference; content identical to it is never re-evaluated. Reuse is the default: only skills that passed with 0 invalid/0 missing and identical inputs (including explicit `--model` or the harness's resolved default model) are reused, a failed skill reruns all cases, any doubt reruns, `--no-reuse` forces a full run, and `score` re-checks reused evidence and marks each skill `run`/`reused` with source suite and commit. Without credentials or budget, stop and block; attach the score report to the PR or bead.
- **Generated files:** Never commit `payload.tar.gz`, `*.pb.go`, `internal/hubui/dist/`, `node_modules/`, or generated Lotan bundles (`index.js` / `index.cjs`).
