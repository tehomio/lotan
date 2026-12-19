---
name: lotan-ux-implement
description: Builds or changes interface code for web, native desktop and TUI surfaces, matching the repository's conventions, accessibility and state handling. Invoke through lotan-ux; not for design decisions, read-only audits or backend work.
disable-model-invocation: true
---

# UX implement — build the interface and hand it to verification

<when-to-use>

[`lotan-ux`](./lotan-ux.md) routed a request to write or change interface
code, with the design already decided or small enough to decide in place.

</when-to-use>

<inputs>

- The surface and policy from [`lotan-ux`](./lotan-ux.md): `paths` bound the
  files you may change; `preview_command`, `preview_url`, `verify_command`
  and `screenshot_dir` tell you how to see and check the result.
- The design spec, when one exists.

</inputs>

<workflow>

1. **Read the neighbours.** Match the repository's components, styling system,
   state management and test idioms. Do not add a dependency or a second
   styling approach when an existing one fits.
2. **Build every state** the design lists, not only the happy path: loading,
   empty, error, stale, destructive. Use semantic elements or the platform's
   native widgets first, then the accessibility wiring in
   [accessibility and ergonomics](./lotan-ux/references/accessibility-and-ergonomics.md).
3. **Apply the surface leaf:** [web](./lotan-ux/references/surface-web.md)
   (tokens, themes, headless primitives, live data) or
   [native desktop](./lotan-ux/references/surface-native-desktop.md) (DPI,
   shortcuts, never blocking the UI thread, accessibility tree).
4. **Use the preview.** Start `preview_command` when set and look at the
   result at the viewports and themes the design names before claiming done.
5. **Test behavior** the repository's way: component or interaction tests for
   what a user can do, not for markup.
6. **Hand off** to [`lotan-ux-verify`](./lotan-ux-verify.md). Do not report
   the work complete before it returns `PASS`.

</workflow>

<outputs>

The changed interface files and tests, and the `lotan-ux-verify` report.

</outputs>

<stop-conditions>

- The change needs files outside `[ux].paths` (backend, protocol, scheduler):
  stop at the boundary and report the contract gap.
- The design leaves a decision open that changes behavior: return to
  [design](./lotan-ux-design.md) rather than guessing.
- Required verification tooling is missing: report it and stop; do not ship
  unverified UI.

</stop-conditions>
