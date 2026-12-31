---
name: lotan-frontier-research-update
description: Refresh the research catalog behind the skill, persona, context and spec standards from new frontier-lab and peer-reviewed findings, mapping each accepted finding to sources and rules with a two-stage promotion policy. Not for auditing a single skill, persona, context or spec file.
disable-model-invocation: true
---

<when-to-use>

The operator asks to refresh the standards' research foundations, or `lotan
standards status` reports stale sources. Run it in the checkout that owns
`internal/researchstd/sources.toml` and the `internal/{skill,persona,context,spec}std`
manifests.

</when-to-use>

<workflow>

1. **Baseline.** Run `lotan standards status --json` and `lotan standards
   check --json`; record every source's `reviewed_at`, status, domains, citing
   rule counts and stale flag, and any integrity failure, before editing.
2. **Gather and triage.** Search frontier-lab publications (Anthropic, OpenAI,
   Google DeepMind, Manus, Moonshot, DeepSeek, Qwen) and peer-reviewed agent
   benchmarks for empirical findings on context engineering, skills, personas,
   multi-agent coordination and agent evals. Accept only primary sources with
   measured evidence; drop hype, anecdotes and vendor marketing, and note why.
3. **Diff and impact.** Map each accepted finding to:
   - `internal/researchstd/sources.toml`: add a source with `key_findings`,
     refresh `reviewed_at`, or mark an older one `superseded` with
     `superseded_by` and migrate the rules citing it;
   - the affected rules in `internal/{skill,persona,context,spec}std/standards.toml`
     and the skill or persona prose they guide, keeping prose free of copied
     rubric lists;
   - an impact preview: run `lotan skill audit`, `lotan persona audit`,
     `lotan context audit` and `lotan spec audit` on the repository and list
     every finding the change newly triggers.
4. **Two-stage promotion.** A new or changed rule lands as `mode = "rubric"`, or
   `mode = "machine"` with `severity = "warning"` and `locked = false`. Promote
   to `severity = "error"` or `locked = true` only with the operator's explicit
   sign-off and a clean corpus pass of `mise run go:skills:lint`, `mise run
   go:personas:lint`, `mise run go:context:lint`, `mise run go:specs:lint` and
   `mise run go:standards:check`.
5. **Verify and hand off.** Bump `catalog_version` and each touched
   `standards_version`, then run `mise run go:test`, `go:standards:check`,
   `go:skills:lint`, `go:personas:lint`, `go:context:lint` and `go:specs:lint`
   until they exit 0.
   Summarise the exact source and rule delta, the impact preview and the
   promotions awaiting sign-off for review.

</workflow>

<stop-conditions>

- The baseline `lotan standards check` fails: report it and fix integrity
  before adding sources.
- A finding lacks a primary source: record it as rejected; never cite it.
- A promotion lacks sign-off or a clean corpus pass: keep it a warning and
  report it as pending.

</stop-conditions>
