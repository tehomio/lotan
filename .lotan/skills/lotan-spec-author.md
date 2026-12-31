---
name: lotan-spec-author
description: Load when creating, splitting, auditing or enforcing OpenSpec behavioral specifications (openspec/specs/**/spec.md) and spec-to-test traceability, including deciding whether material belongs in a canonical spec. Not for implementing code, running Research discovery, or authoring skills, personas or agent context.
---

<when-to-use>

Any request to author, split, restructure, review, audit or enforce OpenSpec
behavioral specifications or spec-to-test traceability; not for implementing
code or running full Research discovery.

</when-to-use>

<workflow>

1. **Placement gate first.** Place each artifact on the single surface that fits:
   - observable behavioral contracts (`SHALL`/`MUST` obligations and testable
     scenarios): canonical `openspec/specs/<domain>/<subdomain>/.../spec.md`;
   - architecture, internal types, trade-offs and failure modes:
     `openspec/changes/<change>/design.md`;
   - operational runbooks, host IPs, ports, sizing, secret paths and human
     guides: `docs/`;
   - always-loaded agent invariants and commands: `AGENTS.md`.
   If the material does not belong in a canonical behavioral spec, name the
   right surface and stop.
2. **Dispatch** and load exactly one sibling:
   - write, split or restructure canonical specs: [create](./lotan-spec-create.md);
   - judge specs against the standards and rubric: [audit](./lotan-spec-audit.md);
   - configure or run bidirectional spec-to-test enforcement:
     [enforce](./lotan-spec-enforce.md).
3. **Close the loop:** `lotan spec audit <path>` (or `python3
   scripts/spec_check.py --lint-only` when `lotan` is absent) and the active
   spec-to-test check must exit 0.

</workflow>

<stop-conditions>

- The material is architecture, operational prose or an agent invariant rather
  than a behavioral contract: route it to `design.md`, `docs/` or `AGENTS.md`
  and stop.
- A linked sibling is missing: run `lotan verify`, then `lotan update
  --assets-only`; never borrow a copy from another install.

</stop-conditions>
