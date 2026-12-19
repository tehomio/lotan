# Agent Tooling

Reference for `lotan`'s harness-neutral personas, skills, workflows, formulas,
and generated adapters.

## Supported Layout

- `AGENTS.md` — standalone repository entrypoint.
- `.lotan/personas/*.md` — canonical neutral core persona definitions.
- `.lotan/skills/*.md`, `.lotan/workflows/*.md` — canonical single-agent and
  multi-agent runbooks.
- `.lotan/adapters/{adapter.toml,tiers.toml}` — adapter manifest and shipped
  4-tier capability ladder.
- `.beads/formulas/{shachar-,mol-shachar-}*.formula.toml` — core workflow DAG
  formulas.
- `.agents/agents/*.md`, `.agents/skills/shachar-*/SKILL.md`,
  `.lotan/agy-agents/*.md` — generated harness adapters kept in sync via
  `mise run go:adapters:render` and verified by `mise run go:adapters:check`.

## 15-Persona SDLC Roster

The core neutral suite ships 14 personas under `.lotan/personas/` across four
capability tiers (`frontier`, `capable`, `balanced`, `efficient`) defined in
`.lotan/adapters/tiers.toml`. Consumer repositories may add domain-specific
overlay personas under `.agents/overlay/personas/` (for example, an
infrastructure seat) and override tier bindings in `.agents/tiers.toml`.

## Overlay layers and modes

Overlays compose in three layers, in order: the user-global
`~/.lotan/overlay/` (trusted), the committed `.agents/overlay/` (untrusted)
and the per-repository home-local `~/.lotan/repos/<key>/overlay/` (trusted).
Each layer has its own `overlay.toml`; an entry may set `mode`:

- `add` (the default) declares a new asset. It is refused (`shadowing`) when
  core or an earlier layer already renders to its destination. A repository
  `add` asset renders the same pointer stub as before
  (``Read `.agents/overlay/...` ``); a home-layer `add` asset points at its
  absolute file.
- `append` (skills, workflows, personas) adds a body after the target's. The
  target must exist in core or an earlier layer (`missing-target`). The
  rendered adapter inlines the target's source body (frontmatter stripped)
  and then, for each layer in order,
  `<!-- lotan-overlay-append: <layer>:<source> -->` and that layer's
  addendum.
- `override` (skills, workflows, personas, formulas) inlines
  `<!-- lotan-overlay-override: <layer>:<source> -->` and the replacement
  body in place of everything before it. The installer does not support
  formula overrides yet, so rendering refuses them.

A materialised formula's first-line `# lotan-overlay-source:` marker is the only
spelling recognised; the pre-rename `lotan` spelling is not.

Scripts are `add`-only. An `append` or `override` entry may set only `mode`
and, for a persona, `exclude_tools`. A composed persona keeps its generated
frontmatter and `## Context brief` ahead of the inlined body. Core personas
with `role = "review"` in `adapter.toml` `[roles]` are read-only seats: an
overlay entry whose `exclude_tools` for one of them drops `edit` or `write` is
refused in every layer, trusted home layers included, not only the untrusted
repository layer. `lotan init`, `update` and `verify` render the
repository layer only for now; `adapters.RenderRepoLayered` composes all three.

## Tier ladder layers and enterprise providers

`tiers.LoadLayered` merges four ladders key by key: the shipped
`.lotan/adapters/tiers.toml`, the user-global `~/.lotan/tiers.toml`, the
committed `.agents/tiers.toml` and the home-local
`~/.lotan/repos/<key>/tiers.toml`. Config load checks `[top_tier]`,
`[spawn_budget.tiers]` and `usage.auth_keys` against that merged ladder.

`[providers.<name>]` binds a provider name used in tier bindings to a backend
(`anthropic`, `openai`, `google`, `bedrock`, `vertex`, `azure-openai`,
`openai-compat`, `anthropic-compat`) with `region`, `project`, `deployment`,
`api_version`, `base_url`, `api_key_env`, `auth_env` and `headers`. `bedrock`
needs `region`; `vertex` needs `project` and `region`; `azure-openai` needs
`base_url` and `deployment`; the `-compat` backends need `base_url`.
`base_url` must be `https://`, or `http://` on a loopback host.

The whole `[providers.*]` table is local-only. It is refused in the committed
`.agents/tiers.toml`, and in `.shachar/adapters/tiers.toml` whenever the core root is
the repository itself, naming the file and the dotted key (never the value). A
repository therefore cannot redirect endpoints or credentials. Define providers in
`~/.shachar/tiers.toml` or `~/.shachar/repos/<key>/tiers.toml`. Both must be `0600`,
owned by you, and not symlinks or hard links; otherwise `tiers.LoadLayered` fails closed
naming the file. Every directory below `~/.shachar` must be `0700` and owned by you, and
`~/.shachar` and your home directory must not be writable by group or others.

In stealth mode (`RepoRoot` blank) the repo tier file and `.agents/overlay/` are skipped,
but the two home tier files and the home overlays still load.

## Scheduler integration test suite

The seam-level integration suite and its governance (policy, budgets,
registration and quarantine rules in
[`docs/testing.md`](testing.md#integration-testing-policy); contract in
`openspec/specs/lotan/testing/spec.md`) has two tiers, both off the bare
`mise run go:test` path:

| Tier | Run with | Notes |
| --- | --- | --- |
| 1 — hermetic (`internal/itest`, `//go:build integration`) | `mise run go:test:it` | `go test -race`, 60s budget; compiles `lotan` and `lotan-server` once in `TestMain`, stubs only external tools. Required on every PR by the `go-integration` CI job. |
| 1, flake-stress | `mise run go:test:it:flake` | Three `-race` passes (`-count=3`); the nightly `nightly_go_it_flake` job. |
| 2 — live (`internal/itest/live`, `//go:build integration_live`) | `mise run go:test:it:live` | Real `bd`/Dolt, multiplexer, OS sandbox and Postgres. Skips absent dependencies; `LOTAN_ITEST_LIVE_STRICT=1` fails instead. |

`mise run go:it:audit` runs the offline `internal/itaudit` engine
(`go run ./internal/itaudit -repo-root . [-diff-base <ref>] [-json]`). It checks
scenario metadata and `SpecRefs` against `openspec/specs/lotan/`, the Tier-1
count and no-sleep budgets, quarantines, orphan fixtures and the
structural manifests (supervisor plugins, Hub routes and RPCs, CLI commands,
trust-boundary config tables), and exits `1` on any error finding. Set
`LOTAN_ITAUDIT_DIFF_BASE=<ref>` (or pass `-diff-base <ref>`) to add the
`spec-drift` check: a `MODIFIED` requirement fails unless a bound `IT-*` file
changed in the branch diff (for example by adding or updating
`// itaudit:drift-reviewed=<change-or-pr>`), and a `REMOVED`
requirement a scenario still references fails. CI runs it inside `go-lint`,
with the PR base ref as the diff base on pull requests.

Before cutting a minor release, run the read-only `lotan-it-audit` skill
(`.lotan/skills/lotan-it-audit.md`, hidden from model invocation, loaded on
request and only when `internal/itest/` and `internal/itaudit/` exist). It runs
the audit (with `-diff-base <previous tag>`), profiles Tier-1 durations
against the budget, inspects quarantines and reports `retire`, `consolidate`
or `fix` candidates without editing anything. The `sdet` and `test-verifier`
personas cover the per-PR side in the Build review gates.
