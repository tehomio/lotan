---
name: lotan-spec-create
description: Author, split or restructure canonical OpenSpec behavioral specifications under openspec/specs/ from the active standards with RFC 2119 obligations, EARS patterns and bold GIVEN/WHEN/THEN scenarios. Invoke through lotan-spec-author; not for auditing existing specs or configuring traceability enforcement.
disable-model-invocation: true
---

<when-to-use>

[`lotan-spec-author`](./lotan-spec-author.md) routed a request to write, split
or restructure canonical OpenSpec specifications, and the placement gate kept
the material on a behavioral spec surface.

</when-to-use>

<workflow>

1. **Read the standards:** run `lotan spec standards` (with `--standards <file>`
   when testing an overlay) to inspect active limits, locked rules, advisory
   rules and `waiver_categories`. Author from that output, not from memory.
2. **Choose a leaf-only bounded-context path:** place each spec at kebab-case
   `openspec/specs/<domain>/<subdomain>/[.../<capability>/]spec.md` (2–4 levels
   deep). Never place `spec.md` in a directory that also contains descendant
   `spec.md` files; split oversized specs (>500 lines or >30 requirements) by
   cohesive capability rather than technical layer, and keep domain `README.md`
   files as concise indexes without append-only `Later delta:` logs.
3. **Author testable contracts:** include non-empty `## Purpose` and
   `## Requirements`, unique `### Requirement: <Title>` headings, uppercase
   RFC 2119/8174 keywords (`SHALL`, `MUST`, `SHOULD`, `MAY`), EARS
   trigger-response phrasing, and at least one `#### Scenario:` per requirement
   using bold `- **GIVEN**`/`- **WHEN**`/`- **THEN**`/`- **AND**` bullets
   covering both happy paths and failure or boundary conditions.
4. **Exclude implementation details and sensitive data:** keep internal types,
   host IPs, ports, sizing, secret paths, machine-local paths (`/home/...`,
   `/Users/...`) and credential tokens out of specs; place operational details
   in `docs/` and internal design choices in `design.md`.
5. **Hand off:** run [`lotan-spec-audit`](./lotan-spec-audit.md) until clean,
   then [`lotan-spec-enforce`](./lotan-spec-enforce.md) to bind behavioral tests
   or justified waivers.

</workflow>

<stop-conditions>

- `lotan spec standards` fails or refuses an overlay (exit 2): report stderr
  verbatim and stop; never author from memory.
- The material fails the placement gate (architecture, operational config or
  agent context): return to [`lotan-spec-author`](./lotan-spec-author.md).

</stop-conditions>
