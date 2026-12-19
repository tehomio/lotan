---
name: lotan-ux
description: Routes user-interface work on web, native desktop and TUI surfaces to research, design, implementation or audit, and hands verification to lotan-ux-verify. Load for screens, flows, layout, design tokens or accessibility changes. Not for backend APIs, infrastructure, or prose docs.
---

# UX — route interface work by surface and intent

Router for the UX suite. Its four working siblings are hidden from the skill
index; load only the one the current intent needs, plus the reference leaves
that fit the surface. Links resolve relative to this file, wherever it is
installed (repository or home).

<when-to-use>

Any request that changes or judges what a person sees and operates: a screen,
flow, navigation, state handling, theme, layout, shortcut or accessibility
behavior, in a web app, a native desktop app (including Rust GUIs) or a TUI.
Do not load it for backend or protocol design, infrastructure, or prose
documentation, even when a UI merely displays the result.

</when-to-use>

<inputs>

- The UX policy: `lotan --json status | jq .lifecycle.ux`. Each field is a
  `{value, source}` pair, so read `.surface.value`: `web`, `native`, `tui` or
  `hybrid`; `.guidance.value` is repo-specific emphasis. A null `surface`
  value means the repository did not opt in: infer the surface from the files
  named in the request (a `package.json` with a UI framework is web; a Rust
  crate with `egui`, `iced`, `gpui`, `tauri`, GTK or similar is native) and
  say which you inferred.
- The request and the files it touches.

</inputs>

<workflow>

1. **Resolve the surface** from the policy or the inference above. A request
   that spans two surfaces is `hybrid`: load both surface leaves.
2. **Classify the intent** and load exactly one sibling:
   - understand users, tasks, friction or success metrics:
     [research](./lotan-ux-research.md);
   - decide structure, tokens, states or component specs:
     [design](./lotan-ux-design.md);
   - build or change the interface: [implement](./lotan-ux-implement.md);
   - judge an existing interface without editing:
     [audit](./lotan-ux-audit.md);
   - prove a change works and is accessible: [verify](./lotan-ux-verify.md).
3. **Load the leaves for the surface**, not all of them: the foundations in
   [industry principles](./lotan-ux/references/industry-principles.md) and
   [accessibility and ergonomics](./lotan-ux/references/accessibility-and-ergonomics.md)
   as the sibling directs, then [web](./lotan-ux/references/surface-web.md)
   for `web`, or [native desktop](./lotan-ux/references/surface-native-desktop.md)
   for `native` and `tui`; both for `hybrid`.
4. **Chain, do not blend.** A request that needs design then build runs the
   siblings in order, each finishing before the next. Every change that edits
   interface files ends in [verify](./lotan-ux-verify.md).

</workflow>

<stop-conditions>

- The request is not about an interface (backend, infra, prose): stop and say
  so rather than forcing a sibling.
- The surface cannot be resolved or inferred: ask which one, instead of
  defaulting to web.
- A linked sibling or leaf is missing: the install is damaged; report it and
  repair the same scope (`lotan verify`, then `lotan update --assets-only`).

</stop-conditions>
