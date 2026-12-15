# Agent Tooling

Reference for `shachar`'s harness-neutral personas, skills, workflows, formulas,
and generated adapters.

## Supported Layout

- `AGENTS.md` — standalone repository entrypoint.
- `.shachar/personas/*.md` — canonical neutral core persona definitions.
- `.shachar/skills/*.md`, `.shachar/workflows/*.md` — canonical single-agent and
  multi-agent runbooks.
- `.shachar/adapters/{adapter.toml,tiers.toml}` — adapter manifest and shipped
  4-tier capability ladder.
- `.beads/formulas/{shachar-,mol-shachar-}*.formula.toml` — core workflow DAG
  formulas.
- `.agents/agents/*.md`, `.agents/skills/shachar-*/SKILL.md`,
  `.shachar/agy-agents/*.md` — generated harness adapters kept in sync via
  `mise run go:adapters:render` and verified by `mise run go:adapters:check`.

## 15-Persona SDLC Roster

The core neutral suite ships 14 personas under `.shachar/personas/` across four
capability tiers (`frontier`, `capable`, `balanced`, `efficient`) defined in
`.shachar/adapters/tiers.toml`. Consumer repositories may add domain-specific
overlay personas under `.agents/overlay/personas/` (for example, an
infrastructure seat) and override tier bindings in `.agents/tiers.toml`.

## Overlay layers and modes

Overlays compose in three layers, in order: the user-global
`~/.shachar/overlay/` (trusted), the committed `.agents/overlay/` (untrusted)
and the per-repository home-local `~/.shachar/repos/<key>/overlay/` (trusted).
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
  `<!-- shachar-overlay-append: <layer>:<source> -->` and that layer's
  addendum.
- `override` (skills, workflows, personas, formulas) inlines
  `<!-- shachar-overlay-override: <layer>:<source> -->` and the replacement
  body in place of everything before it. The installer does not support
  formula overrides yet, so rendering refuses them.

The composition markers and a materialised formula's first-line
`# <product>-overlay-source:` marker are recognised under both product
spellings, `lotan` and the legacy `shachar`; the renderer still emits the
legacy spelling until the asset rename lands (see `rebrand-to-lotan`).

Scripts are `add`-only. An `append` or `override` entry may set only `mode`
and, for a persona, `exclude_tools`. A composed persona keeps its generated
frontmatter and `## Context brief` ahead of the inlined body. Core personas
with `role = "review"` in `adapter.toml` `[roles]` are read-only seats: an
overlay entry whose `exclude_tools` for one of them drops `edit` or `write` is
refused in every layer, trusted home layers included, not only the untrusted
repository layer. `shachar init`, `update` and `verify` render the
repository layer only for now; `adapters.RenderRepoLayered` composes all three.

## Tier ladder layers and enterprise providers

`tiers.LoadLayered` merges four ladders key by key: the shipped
`.shachar/adapters/tiers.toml`, the user-global `~/.shachar/tiers.toml`, the
committed `.agents/tiers.toml` and the home-local
`~/.shachar/repos/<key>/tiers.toml`. Config load checks `[top_tier]`,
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
