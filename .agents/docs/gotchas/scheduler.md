# Scheduler Gotchas

## The repo-local install scope of this repository is the committed source tree

`tehomio/lotan` is the source repository from which `shachar`'s embedded
`payload.tar.gz` archive is built (`internal/install/scope.go` detects it via
`PayloadSourceMarker = "internal/payload/gen/main.go"`). Do not run
`shachar init` to overwrite tracked `.lotan/` or `.beads/formulas/` assets in
this repository; edit the canonical sources directly and regenerate adapters
with `mise run go:adapters:render`.

## Telemetry names are lotan-spelled constants

`internal/telemetry` (`attrs.go`, metric constants) and the Lotan extension
(`.lotan/harness/lotan/src/attrs.ts`) hold the only spelling of every custom
span, metric and attribute name: `lotan.*` (`lotan.version` for the version).
There is no namespace switch and no rename on export. Use the constants; never
hand-write `lotan.*` keys.
