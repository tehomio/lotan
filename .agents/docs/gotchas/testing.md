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
- A supervisor runner with a live harness triages every new question with the
  LLM before opening its prompt pane (`question_triage.go`). A test that pins
  pane mechanics rather than triage sets `PromptConfig.TriageTimeout: -1`.
- Pass `lotan skill eval prepare ... --out` an absolute directory outside the
  repo (e.g. `/tmp/<name>`): the default relative `.lotan/eval-runs/...` plan
  makes every code grader resolve its script under the trial work dir, so all
  graders fail with "can't open file" and the score is meaningless.
