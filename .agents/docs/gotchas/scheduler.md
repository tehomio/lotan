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
`internal/cli`). Under `[repo] mode = "stealth"` (set only by a local layer)
the committed policy is never opened at all.

## Telemetry names stay tevel-spelled in code; the namespace renames on export

`internal/telemetry` (`attrs.go`, metric constants) and the Lotan extension
(`.shachar/harness/lotan/src/attrs.ts`) keep the canonical `tevel.*` spelling.
Under `[telemetry] namespace = "lotan"` the providers rename spans, events,
logs, instruments and points to `lotan.*` (`tevel.shachar.version` becomes
`lotan.version`) on the way out (`namespace.go`, `otel.ts`). Use the
constants; never hand-write `lotan.*` keys. Code that *reads* attributes back
(OTEL_RESOURCE_ATTRIBUTES in the extension, worker env merging) must accept
both spellings, because a lotan-namespace worker inherits `lotan.*` keys.
