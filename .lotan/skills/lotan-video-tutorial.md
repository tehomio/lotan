---
name: lotan-video-tutorial
description: Author a narrated step-by-step tutorial slide deck (deck.json plus HyperFrames sources) for one declared user action, with prerequisites, verified commands, checkpoints and troubleshooting. Invoke through lotan-video; not for summaries, rendering or prose docs.
disable-model-invocation: true
---

# Video tutorial — teach one declared action

<when-to-use>

[`lotan-video`](./lotan-video.md) classified the request as a tutorial and the
requester named the target action (for example "enqueue a drain"), and the
host preflight passed.

</when-to-use>

<inputs>

- The target action in the requester's words, the audience, and the output
  directory (`docs/videos/<slug>/`).
- Optional duration bounds; default 180 to 420 seconds in total.

</inputs>

<workflow>

1. **Confirm the action** is concrete and doable in this repository. If it is
   ambiguous or absent, stop (see stop conditions).
2. **Walk the action for real.** Read the docs and code for it and run each
   step's command, recording verbatim output. List prerequisites from what the
   run actually needed.
3. **Outline** prerequisites; one slide per step with its command and expected
   output; a `checkpoint` slide after each group of steps showing how to verify
   success; common failures with the real error text and its fix; a recap.
4. **Write `deck.json`** to the schema in `<outputs>`, at most 45 spoken words
   and 6 on-screen lines per slide. Use `terminal-demo` for steps and
   `checkpoint` for verification. Follow the
   [deck spec](./lotan-video/references/deck-spec-and-theme.md) for theme
   tokens and animation patterns.
5. **Write the HyperFrames sources** (`index.html`, `styles.css`,
   `slides/*.js`) from the captured output, never edited to look better.
6. **Hand off** to [`lotan-video-render`](./lotan-video-render.md) with the
   deck path and duration bounds derived from the deck, not the summary
   default.

</workflow>

<outputs>

`deck.json` with `title`, `mode: "tutorial"`, `fps: 30`, `width: 1920`,
`height: 1080`, `theme` (a string: `"dark-technical"` unless the requester
names another), `voice`, `padding_s` and `slides[]`. Each slide has
`id` (unique, `[A-Za-z0-9][A-Za-z0-9_-]*`), `title`, `narration`,
`visual_kind` (`title`, `bullets`, `terminal-demo`, `ui-mockup`, `diagram` or
`checkpoint`), `min_duration_s`, optional `padding_s`, and `audio_path` and
`duration_s` both `null` until rendering sets them.

</outputs>

<stop-conditions>

- The target action is missing or ambiguous: ask once for it; do not pick one.
- A step cannot be run or its output verified: stop at that step and report
  it; never invent a command, flag or output.
- A checkpoint has no observable expected result: drop the step or report the
  gap; an unverifiable checkpoint teaches nothing.

</stop-conditions>

<references>

- [Deck spec and theme](./lotan-video/references/deck-spec-and-theme.md): full
  schema, theme tokens and animation patterns.
- [`lotan-video-render`](./lotan-video-render.md): the next step.

</references>
