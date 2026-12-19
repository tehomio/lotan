# Industry principles

Platform-agnostic foundations for [`lotan-ux`](../../lotan-ux.md) and its
siblings. Cite the principle by name in findings; surface details live in the
[web](./surface-web.md) and [native desktop](./surface-native-desktop.md)
leaves, and accessibility in
[accessibility and ergonomics](./accessibility-and-ergonomics.md).

## Nielsen Norman Group: ten usability heuristics

1. Visibility of system status: show what is happening and how fresh it is.
2. Match between system and the real world: use the user's words.
3. User control and freedom: undo, cancel, escape from any state.
4. Consistency and standards: same thing, same look and behavior; follow
   platform conventions.
5. Error prevention: constrain input, confirm destructive acts.
6. Recognition over recall: keep options visible; do not make people remember.
7. Flexibility and efficiency: accelerators (shortcuts, palette) for experts.
8. Aesthetic and minimalist design: every extra element competes with the
   needed ones.
9. Help users recognize, diagnose and recover from errors: plain language,
   cause, next step.
10. Help and documentation: findable, task-focused, short.

## Google

- **Material Design 3:** semantic color roles (surface, on-surface, primary,
  error) over raw hex; tonal surface elevation instead of heavy shadows;
  adaptive layouts keyed to window size classes (compact, medium, expanded);
  motion that explains cause and effect.
- **HEART** (Happiness, Engagement, Adoption, Retention, Task success): choose
  the one or two dimensions a change should move and name a signal for each.
  For tools, task success (completion, time, error rate) usually leads.
- **RAIL and Core Web Vitals:** acknowledge input within about 100 ms; keep
  animation at one frame per 16 ms; do background work in chunks under 50 ms;
  avoid layout shift (CLS at or under 0.1); keep interaction latency (INP)
  at or under 200 ms and loading (LCP) at or under 2.5 s.

## Meta: React ergonomics and design systems

- Colocate state with the component that owns it; lift only when shared.
- Be explicit about optimistic versus confirmed feedback: show the pending
  state, then reconcile, and roll back visibly on failure.
- Give every async region a loading, empty and error boundary so one failure
  does not blank the page.
- Build from composable accessible primitives; a design system is a single
  source of truth for tokens, and one-off styles are debt.

## Netflix: Hawkins and operational interfaces

- Dark, high-contrast studio and operations surfaces: reduce glare, keep
  status colors distinguishable.
- Progressive disclosure of dense metadata: summary first, detail on demand.
- Predictable keyboard focus movement through dense lists and grids.
- Live data updates without jank: update in place, preserve scroll, focus and
  selection.

## Apple Human Interface Guidelines

- Clarity, deference to content, depth through layering; prefer platform
  controls and behavior over custom ones.
- Destructive confirmations use an explicit verb and object ("Delete
  supervisor"), never a bare "OK"; the safe choice is the default.
- Use the platform's standard shortcuts and menu placement.
- Respect reduced motion, text size and contrast preferences.

## Operational console patterns (Linear, Vercel, Datadog)

- Dense but scannable: tabular numerals for columns of figures, consistent
  row height, aligned units.
- Persistent workspace navigation plus a quick switcher or command palette
  (`Cmd/Ctrl+K`) for experts.
- Status badges combine icon, label and color; never color alone.
- Streaming views never hijack scroll: pin to the end only when the user is
  already there, otherwise offer a "jump to latest" control.
