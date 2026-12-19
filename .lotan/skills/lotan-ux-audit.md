---
name: lotan-ux-audit
description: Reviews an existing interface read-only against usability heuristics, WCAG 2.2 AA, density, keyboard ergonomics and platform conventions, returning severity-ranked findings. Invoke through lotan-ux; not for editing files, designing fixes or running the verification gate.
disable-model-invocation: true
---

# UX audit — read-only critique with ranked findings

<when-to-use>

[`lotan-ux`](./lotan-ux.md) routed a request to judge an interface, a diff or
a screenshot set without changing anything.

</when-to-use>

<inputs>

- The surface and policy from [`lotan-ux`](./lotan-ux.md).
- The artifact: source files, a diff, a running preview or screenshots.

</inputs>

<workflow>

1. **Stay read-only.** Never edit or write files; a finding is a report, not
   a patch.
2. **Inspect** the artifact against, in order: the heuristics in
   [industry principles](./lotan-ux/references/industry-principles.md); the
   accessibility checks in
   [accessibility and ergonomics](./lotan-ux/references/accessibility-and-ergonomics.md);
   then the surface leaf, [web](./lotan-ux/references/surface-web.md) or
   [native desktop](./lotan-ux/references/surface-native-desktop.md).
3. **Check what you can observe.** Read source for roles, names, focus order
   and states; look at screenshots for contrast, overflow, clipping and
   overlap in each theme and size. State what you did not observe instead of
   assuming it passes.
4. **Rank each finding** `blocker` (task impossible or WCAG AA failure),
   `major` (task slowed or error-prone), `minor` or `nit`, with the location,
   the principle it breaks and the smallest fix direction.
5. **Return** findings highest severity first, then what passed, then what
   was not checked.

</workflow>

<outputs>

Severity-ranked findings (location, evidence, principle, fix direction), a
list of verified-good areas, and an explicit not-checked list.

</outputs>

<stop-conditions>

- Asked to fix what you found: stop and route to
  [implement](./lotan-ux-implement.md); an audit does not edit.
- Nothing to inspect (no source, preview or screenshots): ask for the
  artifact instead of reviewing from memory.
- This is not the pass/fail gate; for that use
  [verify](./lotan-ux-verify.md).

</stop-conditions>
