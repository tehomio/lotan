# Accessibility and ergonomics

Baseline every surface meets; used by all `lotan-ux` siblings and by
[`lotan-ux-verify`](../../lotan-ux-verify.md). Surface specifics:
[web](./surface-web.md), [native desktop](./surface-native-desktop.md).

## W3C WCAG 2.2, level AA

- Contrast (1.4.3, 1.4.11): 4.5:1 for normal text, 3:1 for large text, UI
  component boundaries, icons that carry meaning and focus indicators. Check
  both themes.
- Do not rely on color alone (1.4.1): pair status color with icon or text.
- Reflow (1.4.10): content works at 320 CSS px wide without two-dimensional
  scrolling; text resizes to 200% without loss.
- Focus: visible (2.4.7) and not hidden by sticky bars or overlays (2.4.11).
  A strong, high-contrast ring is the target (2.4.13 is AAA).
- Target size (2.5.8): pointer targets at least 24 by 24 CSS px or spaced
  to match; prefer 40 px or more for primary controls.
- Dragging (2.5.7): every drag has a single-pointer alternative.
- Authentication and entry (3.3.7, 3.3.8): allow paste and password
  managers; do not make people re-enter what they gave.
- Name, role, value (4.1.2) and status messages (4.1.3): every control has an
  accessible name; updates are announced without stealing focus.

## WAI-ARIA Authoring Practices

- Prefer native elements; add ARIA only to fill a gap.
- **Dialog:** focus moves in, is trapped, `Escape` closes, focus returns to
  the trigger; modal content is labelled.
- **Tabs:** `tablist`, `tab`, `tabpanel`; arrow keys move between tabs, one
  tab stop.
- **Combobox / command palette:** input with `aria-expanded`, a listbox and
  `aria-activedescendant` for the highlighted option.
- **Live regions:** `aria-live="polite"` for progress and results,
  `role="alert"` only for urgent errors.
- **Landmarks:** `header`, `nav`, `main`, a skip link, one `h1`, no skipped
  heading levels.

## Native accessibility trees

- Every widget exposes role, accessible name, value and state through the OS
  accessibility API: AccessKit (Rust), NSAccessibility (macOS), UI Automation
  (Windows), AT-SPI (Linux).
- Tab order follows reading order; every action is reachable without a
  pointer.
- Respect system font scaling, high-contrast and reduced-motion settings.
- Announce changes (completion, errors) to the screen reader without moving
  focus.

## Ergonomics

- Keyboard first: every action has a keyboard path; shortcuts are
  discoverable and do not clash with the platform or the screen reader.
- Feedback within 100 ms of input; long work shows progress and can be
  cancelled.
- Motion is brief, purposeful and removed under reduced-motion settings.
- Confirm destructive acts with a labelled dialog, not a generic prompt.
