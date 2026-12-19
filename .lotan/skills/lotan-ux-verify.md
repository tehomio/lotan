---
name: lotan-ux-verify
description: Verifies a changed user interface fail-closed before it merges, with browser checks and screenshots for web, the configured verify command and screenshots for native or TUI, WCAG 2.2 AA and a clean console. Not for authoring designs, writing backend tests, or skipping browser/native UI checks.
---

# UX verify — fail-closed gate for interface changes

Runs standalone and as the Build `ux-verify` step. It reports `PASS` only when
every check required for the surface ran and succeeded; missing tooling is a
block, never a skip.

<when-to-use>

An interface file changed and someone needs proof it renders, works and is
accessible: after [`lotan-ux-implement`](./lotan-ux-implement.md), in the
Build `ux-verify` step, or on request. Do not load it to design or build the
interface, to review without running anything ([`lotan-ux-audit`](./lotan-ux-audit.md)),
or for backend tests.

</when-to-use>

<inputs>

- The policy: `lotan --json status | jq .lifecycle.ux`, each field a
  `{value, source}` pair: `surface`, `verify_command`, `preview_command`,
  `preview_url`, `screenshot_dir`; a null `value` means unset.
- The branch diff, to know which screens changed. With a null `surface` value,
  infer the surface from the changed files and state it.

</inputs>

<workflow>

1. **Resolve the required checks** from the surface using the dispatch matrix
   in [verification rubric](./lotan-ux-verify/references/verification-rubric.md).
   `web` needs a browser check; `native` and `tui` need `verify_command`;
   `hybrid` needs both.
2. **Confirm the tooling exists** before running anything: Playwright (MCP or
   the project's runner) for web, `verify_command` set and runnable for
   native, TUI and hybrid. Missing tooling ends the run as `BLOCKED`.
3. **Run the checks.** Start `preview_command` when set and drive the changed
   screens through the browser; run `verify_command` and read its failures,
   not just its exit code. Require zero console and page errors and no
   serious or critical WCAG 2.2 AA violations (see
   [accessibility and ergonomics](./lotan-ux/references/accessibility-and-ergonomics.md)).
4. **Capture screenshots** into `screenshot_dir` (or a scratch directory) for
   each changed screen in every supported theme and, for web, desktop and
   mobile widths. The surface leaves,
   [web](./lotan-ux/references/surface-web.md) and
   [native desktop](./lotan-ux/references/surface-native-desktop.md), name the
   harness patterns.
5. **Look at the screenshots** with an image-capable read and apply the
   inspection checklist in the rubric. A screenshot you did not open is not
   evidence.
6. **Report** in the rubric's structured format: one `RESULT` line, the
   surface, one `CHECK` line per required check, and findings for anything
   not passing. Derive `RESULT` from the checks; never from intent.

</workflow>

<outputs>

The structured report from the rubric: `RESULT: PASS|FAIL|BLOCKED`,
`SURFACE`, `CHECK <name>: <status>` lines and `FINDINGS`.

</outputs>

<stop-conditions>

- Playwright unavailable on `web` or `hybrid`, or `verify_command` unset or
  not runnable on `native`, `tui` or `hybrid`: report `BLOCKED`, name the
  missing tool, and escalate to a human. Never substitute unit tests, a
  static read or "looks fine".
- Any required check fails: report `FAIL` with findings; do not edit the
  interface to make the gate pass.
- The surface is ambiguous and cannot be inferred: report `BLOCKED` and ask.

</stop-conditions>

<references>

- [Verification rubric](./lotan-ux-verify/references/verification-rubric.md):
  dispatch matrix, failure gates, screenshot checklist and report format.

</references>
