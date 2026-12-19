# lotan/configuration Specification Delta

## ADDED Requirements

### Requirement: Lifecycle UX table fields and layering

`.lotan/adapters/lifecycle.toml`, `.agents/lifecycle.toml`, `~/.lotan/lifecycle.toml`, and `~/.lotan/repos/<key>/lifecycle.toml` SHALL accept an optional `[ux]` table (`surface`, `paths`, `guidance`, `preview_command`, `preview_url`, `verify_command`, `screenshot_dir`). `lifecycleconfig.ResolveLayered` SHALL merge fields in `Core -> Global -> Repo -> HomeLocal` order with per-field `Source` attribution, default unset fields to `core` when `[ux]` is omitted, and never execute commands.

#### Scenario: Absent UX table resolves inactive core defaults

- **WHEN** no layer defines `[ux]`
- **THEN** `lifecycleconfig.ResolveLayered` returns `ux.surface = nil`, `ux.paths = []`, and nil optional strings with `source = "core"`, adding no `ux-designer` entry to `package_owners`

#### Scenario: Home-local layer overrides or clears repo UX fields

- **WHEN** `.agents/lifecycle.toml` sets `ux.surface = "web"`, `ux.paths = ["internal/hubui/"]`, `ux.preview_url = "http://127.0.0.1:4173"`, and `ux.guidance = "repo"`, and `~/.lotan/repos/<key>/lifecycle.toml` sets `ux.preview_url = "http://127.0.0.1:5173"` and `ux.guidance = ""`
- **THEN** `lifecycleconfig.ResolveLayered` returns `ux.preview_url = "http://127.0.0.1:5173"` (`source = "home-local"`) and `ux.guidance = nil` (`source = "home-local"`)

### Requirement: Lifecycle UX table validation

`ux.surface` SHALL accept `"web"`, `"native"`, `"tui"`, or `"hybrid"` and SHALL be required when `ux.paths` is non-empty. `ux.verify_command` SHALL be required when `ux.paths` is non-empty and `ux.surface` is `"native"`, `"tui"`, or `"hybrid"`. `ux.paths` and `ux.screenshot_dir` SHALL be clean relative paths, and `ux.preview_url` SHALL be an absolute `http://` or `https://` URL with host and no userinfo. Invalid fields SHALL fail load naming `ux.<key>`.

#### Scenario: Native desktop repository without verify_command is refused

- **WHEN** `.agents/lifecycle.toml` sets `[ux]` with `surface = "native"` and `paths = ["crates/ui/"]` but omits `verify_command`
- **THEN** `lifecycleconfig.ResolveLayered` fails naming `ux.verify_command` and `lotan verify` reports a lifecycle finding

#### Scenario: Paths without surface is refused

- **WHEN** a layer sets `[ux]` with `paths = ["web/"]` and no layer sets `ux.surface`
- **THEN** `lifecycleconfig.ResolveLayered` fails naming `ux.surface`

#### Scenario: Invalid path, URL, or surface is refused naming the key

- **WHEN** a layer sets `ux.surface = "mobile"`, `ux.paths = ["../web/"]`, `ux.preview_url = "ftp://localhost:3000"`, or `ux.screenshot_dir = "/tmp/shots"`
- **THEN** `lifecycleconfig.ResolveLayered` fails naming the offending `ux.<key>`

### Requirement: Lifecycle UX `package_owners` binding and clash refusal

When effective `ux.paths` is non-empty, `lifecycleconfig.ResolveLayered` SHALL append `{persona: "ux-designer", engineer_tier: "none", paths: ux.paths.value, source: ux.paths.source}` to `package_owners`. If `.agents/overlay/overlay.toml` also registers a `package_owner = true` persona named `ux-designer`, resolution SHALL refuse the duplicate owner registration.

#### Scenario: Web repository binds `ux-designer` package ownership

- **WHEN** `.agents/lifecycle.toml` sets `[ux]` with `surface = "web"` and `paths = ["internal/hubui/"]`
- **THEN** `lifecycleconfig.ResolveLayered` includes `{persona: "ux-designer", engineer_tier: "none", paths: ["internal/hubui/"], source: "repo"}` in `package_owners`

#### Scenario: Duplicate ux-designer owner between `[ux]` and overlay manifest is refused

- **WHEN** `.agents/lifecycle.toml` sets `[ux]` with `surface = "web"` and `paths = ["web/"]` and `.agents/overlay/overlay.toml` declares `[personas.ux-designer]` with `package_owner = true`
- **THEN** `lifecycleconfig.ResolveLayered` returns an error naming the duplicate `ux-designer` package owner
