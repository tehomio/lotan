# Scheduler Gotchas

## The repo-local install scope of this repository is the committed source tree

`tehomio/lotan` is the source repository from which `shachar`'s embedded
`payload.tar.gz` archive is built (`internal/install/scope.go` detects it via
`PayloadSourceMarker = "internal/payload/gen/main.go"`). Do not run
`shachar init` to overwrite tracked `.shachar/` or `.beads/formulas/` assets in
this repository; edit the canonical sources directly and regenerate adapters
with `mise run go:adapters:render`.

## The committed `.agents/scheduler.toml` is default-deny

`internal/config` admits only the keys listed in `committableKeys`
(`internal/config/enterprise.go`) in a committed layer; every other known key,
including any field you add to `Config`, is local-only and refused at load.
Add a new key to the allowlist only when a merged line setting it cannot run
host commands, redirect a credential or endpoint, or weaken a local cap. Test
fixtures that set a local-only key write it to the home-local layer
(`writeHomeLayer` / `loadLocal` in `internal/config`, `writeTempRepoLocal` in
`cmd/shachar`). Under `[repo] mode = "stealth"` (set only by a local layer)
the committed policy is never opened at all.
