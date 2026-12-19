# Integration-suite fixtures

Fixtures for the Tier-1 scenarios in `internal/itest/*_test.go`
(`//go:build integration`).

## Layout

- One subdirectory per seam, named after the scenario file's boundary:
  `conductor/`, `hub/`, `supervisor/`, `isolation/`, `trust/`, `throttle/`.
  A seam's fixtures live only under its own directory, so the seams stay
  file-disjoint.
- Wire and CLI JSON goldens (compared with `testutil.Golden`) are named after
  the scenario and the output they pin, for example
  `hub/IT-HUB-04.state.golden.json`.
- Shim seeds are JSON in the typed shim-state shape of `shims_test.go`
  (`BdState`, `GhState`, `PiState`, `AgyState`). Name them
  `<seam>/<scenario>.<tool>.json`. Load a seed and pass it to
  `Env.InstallShim`. Seeds that are a few lines long can stay as Go literals
  in the test.

## Rules

- Every file here except this README must be referenced by a
  `*_test.go` in `internal/itest/`. `internal/itaudit` fails on orphaned
  fixtures. Delete a fixture in the same change that retires its scenario.
- Fixtures hold no real secrets, tokens, hostnames or personal data. Use
  sentinel values such as `itest-…` or `s.itest-vault-token`. Redaction
  scenarios assert that those sentinels never appear in output.
- Keep fixtures small and deterministic: no timestamps that a scenario
  compares against the wall clock, and no machine-specific absolute paths.
  The `Env` paths are per-test temp directories, so a golden must normalize
  them before comparing.
- Tier-2 live scenarios (`internal/itest/live/`) do not read from this
  directory. They create their state against the real backends at run time.
