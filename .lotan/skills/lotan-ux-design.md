---
name: lotan-ux-design
description: Specifies information architecture, navigation, semantic design tokens, state matrices and component behavior for a web, native desktop or TUI interface. Invoke through lotan-ux; not for writing production code, auditing or verifying.
disable-model-invocation: true
---

# UX design — structure, tokens, states and component specs

<when-to-use>

[`lotan-ux`](./lotan-ux.md) routed a request to decide how an interface is
organized and how it behaves, before or without building it.

</when-to-use>

<inputs>

- The surface and policy (`guidance` included) from
  [`lotan-ux`](./lotan-ux.md).
- Research output or the friction already known, and the existing design
  system or tokens in the repository.

</inputs>

<workflow>

1. **Reuse before inventing.** Read the repository's existing tokens,
   components and conventions; extend them. A new pattern needs a reason the
   existing ones fail.
2. **Structure.** Define the information architecture: what lives where,
   navigation depth, the primary action per screen, and how a power user
   reaches anything by keyboard (switcher, palette, shortcuts).
3. **Tokens.** Specify semantic tokens, never raw values: surface and text
   roles with contrast pairs, a type scale, spacing, elevation, radius and
   motion durations, for every supported theme. Check pairs against the
   contrast thresholds in
   [accessibility and ergonomics](./lotan-ux/references/accessibility-and-ergonomics.md).
4. **State matrix.** For each screen and component list loading, empty,
   error, offline, stale, partial and destructive states, and what the user
   sees and can do in each. Destructive actions name the verb and the object.
5. **Component specs.** For each component: anatomy, variants, keyboard and
   focus behavior, accessible name and role, responsive or window-size
   behavior. Apply the surface leaf:
   [web](./lotan-ux/references/surface-web.md) or
   [native desktop](./lotan-ux/references/surface-native-desktop.md), and the
   foundations in
   [industry principles](./lotan-ux/references/industry-principles.md).
6. **Return** the spec as tokens, state matrix and component list that
   [implement](./lotan-ux-implement.md) can build without further design
   decisions.

</workflow>

<outputs>

An information architecture, a token set per theme, a state matrix and
component specs, with the rejected alternatives and why.

</outputs>

<stop-conditions>

- The user task is unknown: send the request back to
  [research](./lotan-ux-research.md) rather than designing blind.
- The design needs a backend capability that does not exist: name the missing
  contract and stop; it is not a design decision.

</stop-conditions>
