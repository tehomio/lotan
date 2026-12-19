# Verification rubric

Used by [`lotan-ux-verify`](../../lotan-ux-verify.md). Fail-closed: absence of
evidence is a block, not a pass.

## Dispatch matrix

| Surface | Required checks | Optional, must pass if run |
| --- | --- | --- |
| `web` | `browser`, `a11y`, `console`, `screenshots` | `verify_command` |
| `native` | `verify_command`, `a11y`, `screenshots` | none |
| `tui` | `verify_command`, `screenshots` | none |
| `hybrid` | union of `web` and `native` | none |

- `browser`: Playwright MCP or the project's Playwright runner exercised the
  changed screens, desktop and mobile widths, in every supported theme.
- `a11y`: no serious or critical WCAG 2.2 AA violations (axe-core for web;
  accessibility-tree assertions for native).
- `console`: zero `console.error` and uncaught page errors.
- `verify_command`: the configured command exited 0 and its output shows the
  UI checks actually ran (not zero tests collected).
- `screenshots`: captured and inspected; see the checklist.

## Failure gates

1. Playwright unavailable or not launching on `web`/`hybrid`: `browser` is
   `unavailable`.
2. `verify_command` unset or not runnable on `native`/`tui`/`hybrid`:
   `verify_command` is `missing`.
3. A required check that was not run is `skipped`.
4. Any required or reported check failing is `fail`.
5. Screenshots claimed but not opened and inspected: `screenshots` is `fail`.

## Screenshot inspection checklist

Open each image; tick every line per theme and size.

- No overflow, clipping or horizontal page scroll; text is not truncated
  without a visible cue.
- Text and controls are readable in dark and in light; focus rings are
  visible against their background.
- Alignment and spacing follow the tokens; no stacked or overlapping elements.
- Charts and SVG: labels do not overlap each other or their marks.
- Badges, icons and status chips render, each with a text or icon cue beyond
  color.
- Mobile (about 390 px wide): content reflows to one column, targets stay
  tappable, nothing sits under fixed bars.

## Report format

```
RESULT: PASS|FAIL|BLOCKED
SURFACE: web|native|tui|hybrid
CHECK browser: pass|fail|unavailable
CHECK verify_command: pass|fail|missing
CHECK a11y: pass|fail|skipped
CHECK console: pass|fail|skipped
CHECK screenshots: pass|fail|skipped
FINDINGS:
- <severity> <where>: <what is wrong>
```

Rules for `RESULT`:

- `FAIL` when any check is `fail`.
- `BLOCKED` when no check failed but a required check is `unavailable`,
  `missing` or `skipped`.
- `PASS` only when every required check is `pass` and every other reported
  check is `pass`; no findings of `blocker` or `major` severity.
- Include a `CHECK` line for each required check; omit checks that do not
  apply to the surface or mark them `na`.
- `FAIL` and `BLOCKED` list at least one finding naming the cause.
