# Web surface

Web specifics for [`lotan-ux`](../../lotan-ux.md) design, implementation and
audit; verification in
[`lotan-ux-verify`](../../lotan-ux-verify.md). Foundations:
[industry principles](./industry-principles.md),
[accessibility and ergonomics](./accessibility-and-ergonomics.md).

## CSS architecture

- Semantic custom properties for color, spacing, radius and type; components
  consume roles (`--surface`, `--text-muted`), never raw values. With
  Tailwind CSS v4, declare them in `@theme` so utilities share one source.
- Themes: set `color-scheme`, honor `prefers-color-scheme`, persist the
  choice in `localStorage`, and apply it before first paint (inline script in
  the document head) to avoid a flash of the wrong theme.
- Responsive by container and breakpoint: design the narrow layout first,
  verify at 390 px and 1440 px wide; tables become cards or scroll within a
  labelled region, never the page.

## Components

- Use headless accessible primitives (Radix, Base UI) for dialog, menu,
  tooltip and tabs instead of `window.confirm()` or hand-rolled focus logic.
- Icon-only buttons carry an accessible name; icons from one set.
- Render user or model text as React or DOM nodes; never inject raw HTML.

## Live data

- SSE and WebSocket views show connection state and reconnect visibly; keep
  the last data, mark it stale.
- Do not hijack scroll: pin only when the user is near the end, else show a
  "jump to latest" control.
- Relative timestamps tick on a timer and expose the absolute time.

## Verification patterns

- Run against a production preview with deterministic mocked REST and SSE
  fixtures; no live backend or network.
- `@playwright/test` drives desktop (1440x900) and mobile (390x844) in dark
  and light; `@axe-core/playwright` asserts no serious or critical WCAG 2.2 AA
  violations; fail on any `console.error` or `pageerror`.
- Write screenshots to a gitignored directory and open them: automated checks
  miss overlap, clipping and unreadable charts.
- Browser binaries install in an explicit setup task, never in `npm ci`.
