# Architecture writing standard

Rules for every sentence and section of an architecture document. The skills
`docs-arch-create`, `docs-arch-update`, and `docs-arch-audit` all judge text
against this file.

## Prose rules

Adapted from ASD-STE100 for software, combined with the Google developer
documentation style guide.

- Use active voice. Write "The scheduler claims the bead", not "The bead is
  claimed".
- Keep descriptive sentences to 25 words or fewer, and procedural sentences to
  20 words or fewer.
- Give each sentence one idea, and each instruction one action.
- Use one term per concept, and keep it across the whole document. If the code
  says `worker`, never alternate with `agent` or `runner` for the same thing.
- Write in present tense and direct language. Drop marketing words, hedges
  ("basically", "should probably"), and vague phrasal verbs ("deal with", "set
  up", "hook into"). Use "handle", "configure", "register".
- Write headings in sentence case: "Core components", not "Core Components".
- Point to concrete things: file paths, package names, binaries, and symbols in
  backticks. A claim without a checkable referent is a defect.
- Define an acronym once, at first use.
- Prefer a short list or table over a paragraph when the content is parallel.

## Document blueprint

Use these five sections, in this order. The blueprint combines the matklad
`ARCHITECTURE.md` pattern, arc42 section intent, and the C4 levels.

1. **Purpose and system context (C4 level 1).** One or two paragraphs: what the
   system does, who or what uses it, and the external systems it depends on or
   serves. A bird's-eye view that a newcomer reads in two minutes.
2. **Containers and boundaries (C4 level 2).** Each binary, service, data store,
   and protocol between them. State process and trust boundaries explicitly:
   which side authenticates, which data crosses, which side owns state.
3. **Core components and code map (C4 level 3, matklad code map).** The major
   packages or modules, what each owns, and where each key invariant lives.
   Answer "where is the thing that does X?" Name directories and types, not
   functions, unless a function is a stable entry point.
4. **Cross-cutting contracts and error-handling strategy.** How errors
   propagate, where retries and backoff apply and their bounds, which
   boundaries fail closed and which warn and continue, and what durability
   guarantees hold. This section appears only in the architecture document,
   never on a Miro board.
5. **Architectural invariants and non-goals.** Properties that future changes
   must preserve, and things the system deliberately does not do. State each as
   a testable sentence.

## Altitude

Write at the level where a change would force a section to change. Prefer the
module map over the call graph. Include internal detail only when a
cross-cutting constraint cannot be understood without it, and then include the
minimum. Operational runbooks, command references, and per-feature behavior
belong in `docs/` pages: link to them instead of copying.

## Stability

Describe structure that changes rarely. Avoid version numbers, counts, line
numbers, dates, and inventories that rot. Reference a directory rather than
enumerating its files. When a section must list items, list the stable set the
reader needs to navigate and say where the full set lives.

## Diagrams in the document

Mermaid is allowed for context and container views. Keep each diagram readable
at one screen, label edges with protocol or direction, and repeat in prose any
fact the diagram alone carries.
