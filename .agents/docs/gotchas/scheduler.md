# Scheduler Gotchas

## The repo-local install scope of this repository is the committed source tree

`tehomio/lotan` is the source repository from which `shachar`'s embedded
`payload.tar.gz` archive is built (`internal/install/scope.go` detects it via
`PayloadSourceMarker = "internal/payload/gen/main.go"`). Do not run
`shachar init` to overwrite tracked `.shachar/` or `.beads/formulas/` assets in
this repository; edit the canonical sources directly and regenerate adapters
with `mise run go:adapters:render`.
