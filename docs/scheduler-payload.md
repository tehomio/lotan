# Scheduler: The Bundled Asset Payload

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Overview](./scheduler.md) · [Overview](./scheduler.md) · [Next →](./scheduler.md)

## What it is

`internal/payload` embeds the repository's neutral agent-asset
suite — runbooks, orchestration prose, role definitions, executable formulas,
the scripts and schema those formulas use, and the adapter render inputs — as
**one gzipped tar**, `payload.tar.gz`. The `lotan` subcommands `init`
(tevel-g0xvi.13), `verify` (tevel-g0xvi.8) and `update` (tevel-g0xvi.11)
consume it through `Entries()`, `Digest()`, `Roots()` and `HarnessBundle()` and nothing else.

## Roots and exclusions

Bundled (`archive.Roots`): `.beads/formulas`, `.lotan/adapters/adapter.toml`,
`.lotan/adapters/agy-tiers.toml`, `.lotan/adapters/lifecycle.toml`, `.lotan/adapters/tiers.toml`, `.lotan/adapters/templates`, `.lotan/harness/gemini/plugins/lotan`,
`.lotan/harness/pi/extensions/lotan`,
`.lotan/personas`, `.lotan/schemas`, `.lotan/scripts`, `.lotan/skills`,
`.lotan/workflows`. That is everything a fleet needs to *run* the suite, the
adapter render inputs a renderer needs to produce harness adapters without
Python, and the Lotan Pi extension and native Antigravity plugin. Their
JavaScript bundles are generated from `.lotan/harness/lotan` and never
committed; the native manifests are tracked. The source tree is not bundled.
User-scope install maps these two roots to Pi’s user-level extension directory
and `~/.gemini/config/plugins/lotan/` respectively; source scope (`tehomio/lotan`) ignores both.
`init` and `update` install these
inputs and render the harness adapters from them, through
`internal/adapters`, which renders from the binary's own embedded
`adapter.toml`, `tiers.toml` and templates, with the committed repository
configuration `.agents/tiers.toml` layered over the embedded default ladder.
A Pi persona's rendered model and thinking come from its tier binding for
`default_provider`; native agents select model and effort at invocation. `.agents/tiers.toml` is repository configuration, never a
payload asset. Which entries each scope expects is stated once, under
[Per-scope expected set](#per-scope-expected-set).

Excluded: overlay content. Overlays live only in the user layers
`~/.lotan/overlay/` and `~/.lotan/overlay/repos/<key>/`, under no payload root,
so nothing beneath them is bundled (committed `.agents/overlay/` is never read
at runtime). `archive.Collect` gathers the entry set. Also excluded: the
rendered harness adapter trees, such as `.agents/skills/*`,
`.agents/agy-agents/*`, and the rendered persona adapters (harness layer,
derived — rendered at install time into the checkout in `tehomio/lotan` or into
the user/repository rendered root in consumer/user scope; see
[Per-scope expected set](#per-scope-expected-set) and never archived);
`.agents/docs/**` (this repository's own fleet knowledge, not the product);
and nothing else: a bare-named formula under `.beads/formulas` is refused by `Build`/`Read`, because only `lotan-`/`mol-lotan-` names are core formulas.
Widening is a one-line change to `Roots`. Tool caches (`__pycache__`, `.venv`,
`.pytest_cache`, `.ruff_cache`, `.mypy_cache`) are skipped by basename;
symlinks and non-regular files are refused. A skill or workflow package's
`evals/` and `tests/` directories, `.lotan/{skills,workflows}/<name>/{evals,tests}`
and everything beneath them (`archive.IsSkillTestPath`), are repository-side test
assets: `Collect` skips them (after the symlink refusal, so a symlink named `evals`
is still an error), `Build`/`Read` refuse such a path, and `verify` never reports
them as `unexpected`. Sibling directories such as `references/` are still bundled.

## Overlays and asset roots

Assets resolve through `internal/assetroots` (`assetroots.Resolve` over
`config.ResolveLayout`), which detects one scope per invocation:

| Scope | Detected when | Core root | Formulas | Rendered root | Tracker |
| --- | --- | --- | --- | --- | --- |
| `source` | `config.IsLotanSource(layout)` (regular `internal/payload/gen/main.go` plus `github.com` `tehomio/lotan` `origin` or `upstream` remote) | the checkout | the checkout `.beads/formulas/` | the checkout | the checkout `.beads/` |
| `consumer` | any other Git repository (forged source markers included) | `~/.lotan/user-assets` | `~/.beads/formulas` | `~/.lotan/repos/<hash>/rendered` | `<checkout>/.beads/` when present, else `~/.lotan/repos/<hash>/tracker` once `init` created it |
| `user` | outside any repository | `~/.lotan/user-assets` | `~/.beads/formulas` | `~/.lotan/user-assets/rendered` | none |

In consumer and user scopes, OpenSpec stays at `<checkout>/openspec/` (for
consumers) and rendered core pointers name absolute
`~/.lotan/user-assets/.lotan/...` paths.

In every scope, the user layers are `~/.lotan/overlay/` (`UserLayerDir`) and
`~/.lotan/overlay/repos/<key>/` (`RepoLayerDir`, consumer and source), where
`<key>` is the lowercase `owner/repo` key parsed from `origin` (`<owner>/<repo>`
on `github.com`, `<host>/<owner>/<repo>` with port stripped on other hosts),
falling back to the 64-hex `repo_key` path hash when `origin` is absent, local,
unparseable or unsafe. Runtime state stays under `~/.lotan/repos/<hash>/`.

Overlays are never payload and are user-level only. The two user layers,
`~/.lotan/overlay/` and `~/.lotan/overlay/repos/<key>/`, compose at render time
into the user and consumer renders (see
[Overlay layers and modes](./agent-tooling.md#overlay-layers-and-modes)); a
committed `.agents/overlay/` is never read. Tier ladders, lifecycle policies and
blast-radius rules resolve across four layers: core, `~/.lotan/overlay/<file>`,
optional committed `.agents/<file>`, and `~/.lotan/overlay/repos/<key>/<file>`
(see [Tier ladder layers and enterprise providers](./agent-tooling.md#tier-ladder-layers-and-enterprise-providers)).
Consumer onboarding is in
[Enterprise and workstation setup](./scheduler-enterprise.md#consumer-zero-commit-onboarding).

## Determinism contract

`archive.Build` writes gzip(tar) with: regular files only, sorted byte-wise by
path, no directory entries; per entry `Typeflag=TypeReg`, `Mode=0644` (always;
disk exec bits are not preserved), `ModTime=1970-01-01 UTC`, `Uid=Gid=0`,
`Uname=Gname=""`, `Format=PAX`; the gzip header is zero (no mtime, name or
comment) at `BestCompression`. `archive.Read` checks each tar entry's
header (regular file, mode, mtime, uid/gid, uname/gname, 64 MiB size cap), its
path and strictly increasing names, and rejects violations; it does not inspect
the gzip header or the tar `Format`. Both `Build` and `Read` also cap the
archive as a whole (4096 entries, 256 MiB of content, checked from header
sizes before any content is read) and refuse two paths that differ only by
case, which would collide on a case-insensitive filesystem. The path rules,
shared with `Build`, require a clean relative `/`-separated valid-UTF-8 path —
no leading `/` or `./`, no `..`, `.` or empty component (`//`), no trailing
`/`, no backslash, no Unicode control character (C0, DEL, C1), format
character (bidi overrides, zero-width joiners, BOM) or line/paragraph
separator, at most 255 bytes per component and 1024 in all — that is a file
root of `Roots` or lies strictly beneath a directory root (a root with an
extension names a single file, one without names a directory; a directory
root's own name is never an entry). These rules make a path safe to join lexically onto an install root;
they say nothing about what is already on disk there, so a writer must still
refuse symlinks and non-directories in every existing path component and
write via temp file and rename, as `install.Reconcile` does. The generator
writes the artifact the same way, through an exclusively created, randomly
named temp file.

The contract is on **decompressed** `(path, content)` pairs. Within one Go
toolchain `Build` is byte-identical run to run (tested), but flate output is
not a constant across Go versions, so nothing compares compressed bytes across
toolchains.

## Why the artifact is an archive, and why it is not committed

`//go:embed` needs a file inside the module at compile time and cannot reach
the asset trees at the repository root (it also rejects `:` in file names), so
only the gzipped artifact is embedded, never the plaintext tree. The artifact
used to be committed so that CI and the release build needed no generate step.
That made it a binary that every change to a bundled file had to rewrite, so it
is generated instead: see [Generating at build time](#generating-at-build-time).

## Generating at build time

`payload.tar.gz` and both Lotan bundles it carries
(`.lotan/harness/pi/extensions/lotan/index.js` and
`.lotan/harness/gemini/plugins/lotan/index.cjs`) are generated at build time
and never committed. All three are in the root `.gitignore`, and those entries
are the only protection: no test refuses a tracked copy. While the archive was
committed, every change to a bundled file rewrote a 700 KB binary that
conflicted with every other such change, and a package that edited a bundled
file could not be green until someone else's step regenerated the archive.

```
mise run go:generate
```

`mise run go:generate` is the one generation entrypoint. It runs in this order:

1. `harness-telemetry:install` installs the adapter's pinned dependencies with
   `npm ci` from the committed `package-lock.json`.
2. `harness-telemetry:bundle` builds both Lotan bundles from
   `.lotan/harness/lotan` (`node build.mjs`, esbuild at the exact version the
   lock pins).
3. `go generate ./...` (run from the repo root) runs every `//go:generate`
   directive: `internal/payload` builds `payload.tar.gz` from the bundled roots,
   the harness assets among them (the only writer of the archive), and
   `internal/hubpb` generates the hub proto Go code with buf (gitignored
   `*.pb.go`).

`go:test`, `go:lint` and `go:test:race` depend on `go:generate`, so the mise
tasks, `test:affected`, `lint:affected` and both CI systems always build and
test against the current tree; the CI Go jobs install Node next to Go for that
reason. The release build (`shachar_release_build` in
`.config/mise/scripts/lotan-release.sh`) builds the bundle and then the
archive, the same install, bundle and `go generate` steps run directly, before
its first compile, and builds nothing when any of them fails. The nightly
publisher counts a change under `.lotan/` or `.beads/formulas/` as
shachar-relevant, because such a change sits outside `cmd/` and `internal/`.
The installed asset path and the asset set are unchanged.

A missing bundle fails the build loudly, never silently. A bare `go build`,
`go install` or `go generate` in a fresh checkout fails (the embed is missing
for a build or install, the bundle root for a generate) and is unsupported. The
supported paths are the mise tasks and the release binaries; `go install
module@version` is out of scope. After editing a bundled file, a bare `go test`
runs against whatever archive is already on disk, so it can be stale: that is
accepted, because running `mise run go:generate` (not a comparison of the
archive with the source tree) is the guarantee that the archive is current.

### Per-harness runtime bundle completeness

Each worker harness that ships a runtime bundle declares its required entries
once, in `archive.HarnessBundles`: `pi` needs
`.lotan/harness/pi/extensions/lotan/index.js`; `agy` needs
`.lotan/harness/gemini/plugins/lotan/{plugin.json,hooks.json,index.cjs}`. A
required file that is missing or empty fails closed, with an error naming the
harness and every offending path:

- `go generate` (`gen`) refuses to write an archive whose collected tree lacks
  any harness's bundle, and `gen -check` refuses an incomplete tree or an
  incomplete archive. Both check every harness, not only the configured ones.
- `payload.HarnessBundle(harness)` returns copies of the embedded entries under
  that harness's bundle directory after the same check, and errors on a harness
  with no bundle.
- `lotan verify` (in a repository whose config loads) calls it for each of `pi`
  and `agy` listed in `[worker] harnesses` and reports a failing `harness-bundle`
  finding when the embedded payload is incomplete.

Nobody owns, prepares or commits the archive or the bundle: a plan lists no
file for either, and a contract written before this change that says to
regenerate or commit one is satisfied by the Go suite passing.
`.lotan/scripts/build_payload.py` once carried a guarded hand-off in which a
consolidation owner prepared and committed the archive for a package; that code
is removed, and the module is now only the reviewed-graph reader that Build's
maintenance code imports. A maintenance graph no longer has to assign the
archive to consolidation.

### Reproducibility of the generated bundle and archive

Two rebuild-and-compare checks back the claim that the generated files are a
function of the commit:

- `mise run harness-telemetry:bundle:check` (the task and workflow names keep
  their `harness-telemetry` spelling) rebuilds the bundle to a temporary file
  with the exact-pinned build tool and fails on any byte difference from the
  generated bundle. It runs in the adapter's own CI pipeline and in
  `test:affected` when the adapter tree changes.
- `mise run go:repro` builds the bundle, `payload.tar.gz` and the four release
  binaries (`lotan` and `lotan-server`, linux/amd64 and darwin/arm64) twice from scratch, each in its own
  clean checkout of `HEAD`, and compares them byte for byte. It runs on the
  pinned toolchains: Go and Node from `mise.lock`, esbuild 0.28.2 from the
  adapter's `package-lock.json`. It is slow by design, is in neither
  `test:affected` nor `lint:affected`, and runs in the nightly.

So the bundle, the archive and each release binary are byte-identical per
commit on the pinned toolchains (across runners the guard is the release
publish digest comparison, not `go:repro`). A source edit is therefore: edit,
run the mise tasks, and commit the source only, never a bundle or an archive.
Size: the bundle is about 1.5 MiB, which inlines the OTLP gRPC exporters and
the local-log serializer. The bundle is embedded whole, so the compressed
`payload.tar.gz` grows with it; it is regenerated by `mise run go:generate` and
stays far under the per-entry and whole-archive caps above.

### The build-time embedding pattern

This is the build-time embedding pattern that M8 (the web UI) reuses: a mise
task builds the Node artifact, `go:generate` runs after it, and the output is
gitignored and embedded into the Go binary. Nothing beyond the pattern's name
is decided here.

## Install scopes and verify

Each invocation resolves one install scope from the working directory (or
`--repo`) through `config.ResolveLayout` and `install.ResolveTarget`:
**`source`** (only `tehomio/lotan`), **`consumer`** (any other Git
repository), or **`user`** (outside any Git repository). `init`, `verify`,
`activate`, and `tiers resolve` all share this detected-scope resolver; `update`
and the release watch always target the user scope (`~/.lotan/user-assets`) and
re-render registered consumers. The removed `--stealth` flag, and `--user` on `activate` and `tiers resolve`, are
hidden and exit `2` naming the plain command before any read or write. On `init`,
`update` and `verify` the hidden `--user` is a deprecated user-scope alias that works
anywhere, reads no repository for scope, assets, registration, migration guards or configuration, and prints one deprecation line to stderr. The one exception is the process-wide telemetry export policy, which still honours the repository's `[telemetry] enabled = false` opt-out read-only; `init --user`'s `telemetry` report covers the user layers alone, not that policy.

### The Lotan bundle and the earlier telemetry bundle

The user-scope install places exactly one extension, `extensions/lotan`, in the
harness's user-level directory. Reconciling a user scope whose Pi directory
still holds the earlier `extensions/tevel-telemetry` bundle (recognised by its
exact approved bytes, never by a banner) first moves that directory, once, into
a private transaction directory under `<Pi agent dir>/shachar-retired/`, outside
Pi's discovery, and only then enables Lotan, so Pi never loads two copies. The
moved copy stays there for rollback. An unknown or modified copy, a symlink or a
path that is not a plain directory is refused, `lotan verify` (in user or
consumer scope) reports the legacy path as modified with a reason, and an
unresolved conflict does not advance the recorded release (the reconcile record
described under [Layout](#layout)).
A repeat reconcile writes nothing. Stop old loops and restart Pi sessions at the
cutover; the attended rollout and rollback steps are in
[`docs/agent-tooling.md`](./agent-tooling.md#harness-telemetry-adapter), not
repeated here.

### Layout

Every entry path in the payload is a `/`-separated relative path. An entry under
a harness prefix (`.lotan/harness/pi/` or `.lotan/harness/gemini/`) is installed
into that harness's user-level directory, with the prefix replaced by it: the
directory and the environment variable that overrides it are named in
[`docs/agent-tooling.md`](./agent-tooling.md#harness-telemetry-adapter), the one
page that names the harness. Harness entries belong to the user/consumer install
only: `tehomio/lotan`'s source scope neither installs nor judges them, while
consumer/user `init`, `verify`, `update` and the release watch manage them. A
missing harness user-level directory (and the directories down to the root's
own) is created with mode `0700`; harness writes follow no symlink in any
existing component and go through a temporary file and a rename, like every
other asset write. Unexpected files are judged only inside a harness root's own
destination directory, and nothing else under the harness user-level directory
is read. Harness assets never count toward whether a scope is installed (so
their presence never makes a never-installed scope look installed), and `update`
and the release watch refresh them when reconciling the user core. Every other
entry lands by scope:

- **Source scope (`tehomio/lotan`):** `<repo>/.lotan/...` and
  `<repo>/.beads/formulas/...` (never reconciled by `update`).
- **Consumer and user scopes:** core under `~/.lotan/user-assets/.lotan/...`,
  formulas under `~/.beads/formulas/...`, user-wide render under
  `~/.lotan/user-assets/rendered/`, and per-repository render under
  `~/.lotan/repos/<hash>/rendered/` (consumer scope).

Outside the payload roots, a release build's `update` and a running loop's
release watch keep a **reconcile record** — which release last reconciled the
user scope — in `$XDG_STATE_HOME/lotan/reconciled/` (else
`~/.local/state/lotan/reconciled/`): `<scope>-<hash>.json` plus a `.lock`. It is
not part of the payload, never under a payload root (so `verify` never reports
it), and never inside a repository checkout. A loop start reconciles a scope only
when its record is absent or older than the loop's release. Each `.lock` is waited on for at most 10 seconds (`update.RecordLockWait`), and the bound is per lock: a loop start reconciling both scopes can wait that long on each in turn. A reconcile that cannot take its lock in that time fails and records nothing. There is one record per
scope and no separate harness record: harness entries are reconciled, and
recorded, with the user scope. Record files an earlier release wrote with a
`harness-` prefix are ignored and left unchanged.

### Verify: states and what they mean

`lotan verify` reads the installed suite and judges each payload entry:

- **Matches:** present and byte-identical to the payload (sha256 hash matches).
- **Modified:** present at the expected path but the content differs or it is not a regular file (a directory or symlink at an expected file path, for example), or it is reached through a symlinked directory below the scope root or harness user directory (detail `symlink in path`; the link is not followed, and `update`/`init` refuse to write through it).
- **Missing:** expected by the payload but absent on disk. A missing asset breaks the runs that need it. Detail `not a directory in path` when a component below the scope root or harness user directory exists but is neither a directory nor a symlink, and `harness directory not resolved` (user scope only) for a harness asset whose user directory was never resolved; `update` and `init` refuse to write both.
- **Unexpected:** present under a payload root but not carried by the payload, or an obsolete marker-bearing adapter (see [Adapters, hooks and reserved paths](#adapters-hooks-and-reserved-paths)) — usually a stale file from an older binary, sometimes one a user added deliberately. Missing and unexpected are always reported separately. A payload directory root (e.g. `.lotan/skills`, `.beads/formulas`) that is a symlink is reported as ONE `unexpected` asset at the root path with detail `symlink` and is not walked (so a symlink to a large or foreign tree cannot drag files from outside the scope into the report); the same holds for a directory root reached through a symlinked directory. A payload directory root that is not a directory is ONE `unexpected` asset with detail `not a directory`. Inside a walked root, a symlinked subdirectory is ONE `unexpected` asset with detail `not a regular file` and is never followed, and a directory more than 64 levels below the payload root is ONE `unexpected` asset with detail `too deep` and is not walked. verify never follows a symlink in any path component below the scope root (or, for a harness asset, below the harness user directory) — exactly the components `update` and `init` refuse to write through — so nothing behind such a link is read or reported; the destination root itself (the scope root, or for a harness asset the harness user directory) may be reached through a symlink. Only files whose basename starts with `shachar-` or `mol-shachar-` are reported as unexpected under `.beads/formulas`; other files there are treated as foreign (from other suites) and ignored. Files are ignored in tool caches (`.venv`, `__pycache__`, `.pytest_cache`, `.ruff_cache`, `.mypy_cache`).

### Exit codes and when to reach for update

- **Exit 0:** every asset matches (the installed suite is clean).
- **Exit 1:** at least one asset is in a state other than matches (modified, missing, or unexpected).
- **Exit 2:** a usage error, a configuration error, or an I/O failure reading files on disk.

`verify` is read-only: it never modifies files, creates directories, or fixes drift, and it has no `--fix` — repair has one path, `update`. Reach for `lotan update` whenever verify reports drift you did not make on purpose: after a binary swap, an interrupted install, or a suspected hand edit. A deliberate edit to an installed asset is reported as `modified` on every run — there is no ignore or pin list, and `update` would overwrite the edit anyway, except at a rendered adapter path whose file lacks the generated-adapter marker, which `update` refuses and leaves in place.

### User scope and shadowing

When verifying in consumer or user scope, `verify` prints an informational
`note:` line for every payload formula that also exists in the checkout's
`.beads/formulas/`, because `bd` loads the checkout copy before
`~/.beads/formulas/` — a green user-core verify does not mean the formula `bd`
runs is the absolute user copy. In consumer repositories, `init`, `update` and
the release watch retire untracked checkout `.beads/formulas/lotan-*` and
`mol-lotan-*` files once no run is live, and `verify` reports tracked leftovers.

### Never-installed scope

When every payload entry is missing and nothing unexpected is present — a scope that was likely never installed — the report says so in one extra text line: "*this scope may never have been installed*". This is still exit 1 (drift), not a distinct state.

### Output format and control characters

The text report on stdout has terminal control sequences scrubbed from all filesystem-derived strings (the scope root, stray file names, shadowing repo paths) to prevent a malicious or corrupted filename from injecting escape sequences into the operator's terminal. The `--json` output is unscrubbed: the JSON encoder escapes control characters itself.

### Formula namespace and foreign files

The `.beads/formulas` directory is a shared namespace: other suites may install their own formulas there. Lotan owns only the names matching `shachar-` or `mol-shachar-` prefixes. This namespace rule is defined in `internal/payload/archive` and applied uniformly: the payload builder and reader refuse a formula entry outside the namespace, and `verify` ignores non-namespace files there as foreign (they belong to other suites).

### Adapters, hooks and reserved paths

`verify` checks the adapter render inputs (`.lotan/adapters/adapter.toml`, `.lotan/adapters/tiers.toml` and templates) that the payload carries, and it checks the rendered harness adapters too: `.agents/skills/<name>/SKILL.md` for each skill and workflow source and one persona adapter per persona at the path `[targets]` in `adapter.toml` routes it to, judged as matches, modified or missing against the rendering of the binary's own payload. An obsolete adapter, a file at an adapter output path (`.agents/skills/<name>/SKILL.md`, or `<name>.md` in the persona output directory, or at the user scope a retired private wrapper `.lotan/pi-resources/skills/<name>/SKILL.md` or a user render output below `rendered/`) that carries the generated-adapter marker but that the binary no longer renders, such as one left behind when a skill or persona is removed from the payload, is reported as `unexpected` and left in place by `update` and `init`. Ordinary unrelated files in `.agents/skills` and the persona output directory are outside adapter ownership: files without the marker or at other paths are not judged, and no symlink there is followed. There is one separate repo-scope migration exception: for each persona currently rendered, its matching legacy `.pi/agents/<name>.md` slot is inspected. A generated-marker file there is retired only after the replacement `.agents/agents/<name>.md` is verified installed; otherwise it is kept and reconciliation refuses it. An unmarked, symlink, or other non-regular legacy slot is left in place and blocks reconciliation because it could shadow the replacement. Other `.pi/agents` files, including marked files without a currently rendered replacement, are untouched. The repository's own check of its committed adapters is `mise run go:adapters:check`, which renders them with this same Go renderer, writes no tracked file and exits non-zero naming each stale, missing or obsolete adapter; there is no separate Python renderer to compare against (see [Package behaviour notes](./scheduler-package-notes.md#internaladapters)). `.agents/docs` is this repository's own fleet knowledge, not part of the product payload, so it is not checked.

**Lotan-only recognition.** The payload ships the `.lotan/` core and only that core is recognised: `internal/adapters` renders from `.lotan/adapters/adapter.toml`, and only the harness prefixes `.lotan/harness/{pi,gemini}/` install into the user directories. `adapters.HasGeneratedMarker` accepts the `lotan-harness-adapters` marker alone, the `.agents/agents.json` key is `_lotan` alone, and `archive.IsCoreFormula` accepts `lotan-` and `mol-lotan-` formula names alone. The bench and `{skill,persona,context}` eval readers accept `lotan.*/v1` schema tags alone. A leftover `.lotan/` install or `shachar-*` wrapper or formula is not recognised, counted as an install, or removed by `verify`, `update` or `init`.

## API

Consumers (`internal/install`'s `Verify` and `Shadowed`, through the `verify` command, and the `init` and `update` commands) call:

- `Entries() ([]archive.Entry, error)` — decodes the artifact afresh.
- `Digest(e) string` — lowercase hex sha256 of the content.
- `Roots() []string` — a copy of `archive.Roots`.
- `Compressed() []byte` — a copy of the embedded bytes.
- `HarnessBundle(harness string) ([]archive.Entry, error)` — the embedded entries of one harness's runtime bundle, after the completeness check under [Per-harness runtime bundle completeness](#per-harness-runtime-bundle-completeness).

### Per-scope expected set

`install.ExpectedEntries(target)` returns the set of entries a scope is
expected to hold, and `init`, `verify`, `update` and the release-watch start
reconcile all share it:

- **Source scope (`tehomio/lotan`):** `Entries()` minus every harness entry (a path under
  `.lotan/harness/`), plus the harness adapters rendered by
  `internal/adapters`.
- **User scope:** rooted at the user core root `~/.lotan/user-assets/`
  (`install.ResolveTarget`), with `.beads/formulas/` entries installed into
  `~/.beads/formulas/` and harness entries into their harness directories.
  It holds `Entries()`, harness entries included, plus the inlined persona
  agents described under
  [User-scope persona agents](#user-scope-persona-agents), the agy plugin
  skill wrappers of every core skill and workflow
  (`adapters.RenderUserGeminiSkills`: each non-excluded
  `.lotan/skills/<name>.md` and `.lotan/workflows/<name>.md`, e.g.
  `lotan-research` and `lotan-build`, at
  `~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md`, carrying the
  source's description, forwarding `disable-model-invocation: true`, opening
  a `UserScopeSkills` wrapper with the lint-first preamble, and pointing at
  `~/.lotan/user-assets/.lotan/{skills,workflows}/<name>.md` by absolute path,
  so an interactive agy session in any directory, a consumer repository with
  no committed `.agents/skills/` included, discovers them; a skill and a
  workflow of one name are refused as an adapter output collision), and the
  user render under `rendered/`
  (`~/.lotan/user-assets/rendered/`): every core adapter plus the
  `~/.lotan/overlay/` layer, each skill wrapper pointing at its source by
  absolute path. Every repo-relative `.lotan/<file>` reference in the
  installed core Markdown, formulas and inlined agents is rewritten to
  `~/.lotan/user-assets/.lotan/<file>` (`install.RewriteCoreRefs`), so
  `verify` judges the rewritten bytes; a home whose path needs shell quoting
  is refused with nothing written. The 16 `adapters.UserScopeSkills` wrappers
  (`lotan-skill-*`, `lotan-persona-*`, `lotan-context-*`,
  `lotan-frontier-research-update`) open with a lint-first preamble; only the
  three `*-author` routers are passively advertised. `lotan skill lint` on a
  rendered wrapper (`<dir>/rendered/.agents/skills/<name>/SKILL.md`, user or
  repository render) or an agy plugin skill wrapper
  (`~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md`) lints the owned
  pair it points at. The private
  `.lotan/pi-resources/` wrappers are no longer rendered: `verify` reports a
  marker-bearing leftover as `unexpected` and a user-scope reconcile retires
  it. So does a marker-bearing Gemini plugin skill wrapper
  `~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md` that an older
  release installed for a skill or workflow the payload no longer carries; an unmarked
  file there stays `unexpected`. A rendered adapter is owned only while it
  carries the generated-adapter marker.
- **Overlay agy agents:** for every repository in `~/.lotan/repos.json` whose
  rendered root exists, each overlay-derived agy agent of its render (an
  add-mode overlay persona, or a core persona an overlay appends to or
  overrides) installs as
  `~/.gemini/config/plugins/lotan/agents/agy-ovl-<h8>-<name>.md`, where `h8`
  is the first 8 hex digits of the SHA-256 of the repository's owner/repo key
  (else its path-hash key). `verify` flags any other `agy-ovl-*` file; a
  reconcile retires a marker-bearing one whose overlay or repository went
  away and leaves an unmarked one in place, reported.
- **Consumer repository render:** `install.InstallRepoRender` renders the core
  plus both user layers into `~/.lotan/repos/<hash>/rendered/` (with
  `.pi/settings.json` and the configured harnesses' adapters), uses the
  checkout's `.beads/` or else runs `bd init` in `~/.lotan/repos/<hash>/tracker/`,
  and adds only the sandbox keys to `~/.lotan/repos/<hash>/config.toml`; it
  writes nothing in the checkout. A per-repository overlay formula is refused.
- **Legacy layouts:** a user install retires the legacy home-root core
  (`~/.lotan/{adapters/*.toml,adapters/templates,personas,schemas,scripts,skills,workflows,pi-resources}`)
  file by file when it equals the payload or carries the generated marker;
  `verify` lists the rest as `legacy-user-core` warnings, which never fail
  it or the post-update health probe.
  `install.MigrateUserLayout` copies old user files forward into
  `~/.lotan/overlay/` and `~/.lotan/overlay/repos/<key>/` once (never
  overwriting, after snapshotting `~/.lotan/overlay` to
  `~/.lotan/migrations/user-scope-default-install/overlay.orig/`), and
  `install.RetireCheckoutInstall` removes a consumer checkout's untracked
  `.lotan/` files that Git also ignores (an untracked, unignored file there is
  left alone), `.beads/formulas/{lotan,mol-lotan}-*.formula.toml` and
  marker-bearing `.agents/` wrappers when no run is live.

### User-scope persona agents

Plain `lotan init` (and `lotan update`) in user or consumer scope renders every
canonical persona with its body inlined and its `.lotan/` references rewritten
to absolute paths, so a worktree or home directory without `.lotan/` still has a
working agent: `~/.gemini/config/plugins/lotan/agents/agy-<name>.md` for
Antigravity (`agy --agent agy-<name>`; review personas keep read-only tools) and
`$PI_CODING_AGENT_DIR/agents/lotan/<name>.md` for Pi (default
`~/.pi/agent/agents/lotan/`; a leftover committed project
`.agents/agents/<name>.md` shadows it until removed). Per-repository overlay
personas also install into `~/.gemini/config/plugins/lotan/agents/` as
`agy-ovl-<h8>-<name>.md` (and are registered by the Lotan Pi extension as
session-scoped runtime agents `lotan-ovl-<name>` with `subagent` call rewrite).
Both sit under the harness roots owned by the user scope: `lotan verify` audits
those directories only, so a sibling user-owned `$PI_CODING_AGENT_DIR/agents/*.md`
is never judged or touched. Plain `lotan activate` outside a repository (and in
a consumer repository, alongside re-rendering
`~/.lotan/repos/<hash>/rendered/.pi/settings.json`) merges only
`subagents.agentOverrides`, `subagents.agentOverridesByProvider` and
`subagents.reviewerBindings` from the tier ladder into
`$PI_CODING_AGENT_DIR/settings.json`, keeping every other key
(`defaultProvider`, `defaultModel`, `packages`, other `subagents` keys) and
writing no `subagents.modelScope`; a symlinked, non-regular or malformed
settings file is refused and left alone. A merge that changes or drops a model
binding the file held (a hand edit, say) first copies the file to
`settings.json.bak-<UTC stamp>` (0600) and prints one `activation: replaced N
model binding(s) ...` line to stderr naming the entries and the backup.

### Dual-tier agy agent placement

Antigravity agents exist in two tiers. In `tehomio/lotan` (source scope),
`mise run go:adapters:render` renders the tracked
`.agents/agy-agents/agy-<name>.md` and points `.agents/agents.json` at that
directory. Everywhere else (consumer and user scopes), the user install supplies
the inlined plugin agents above (`agy-<name>.md` for core personas, plus
`agy-ovl-<h8>-<name>.md` for registered consumer overlay personas), which cover
any consumer worktree or home directory with no `.lotan/` or
`.agents/agy-agents/`. Pi registers `lotan-agy-<persona>` only for a persona
with a discoverable `agy-<persona>.md` (or matching `agy-ovl-<h8>-<persona>.md`
in that repository's session). In a consumer session a core persona an overlay
appends to or overrides runs its `agy-ovl-<h8>-<persona>.md`, not the core
`agy-<persona>.md`.

**Migration from `.lotan/agy-agents/`.** Source-scope agy agents moved from the
gitignored `.lotan/agy-agents/agy-<name>.md` to the tracked
`.agents/agy-agents/agy-<name>.md`. `verify` reports a marker-bearing leftover
in the old directory as `unexpected`; `init` retires it (listed as `retired`)
once the replacement matches, never touching an unmarked file or a symlink.
Consumer checkouts no longer commit generated agy agents at all (`verify`
reports leftover committed `.agents/agy-agents/` files).

**Retired `shachar-skill-authoring`.** The earlier router and its companions
are no longer in the payload. In a repository, `update` reaps nothing; delete
`.agents/skills/shachar-skill-authoring/` by hand or re-render the adapters.
Leftovers in the legacy home-root core are retired or reported as described
under [Per-scope expected set](#per-scope-expected-set).

Installed-ness for `update` still counts only entries under `Roots()`.

## Notes

- Asset file names use a hyphen namespace (`lotan-build.md`), never `:` —
  see [agent-tooling](./agent-tooling.md#asset-identity-the-shachar--prefix).
- This package adds no Go dependency; any future one follows the dependency
  policy in `.agents/docs/decisions/shachar-go-dependencies.md`.
