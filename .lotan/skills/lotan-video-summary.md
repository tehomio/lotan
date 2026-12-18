---
name: lotan-video-summary
description: Author a 3-7 minute narrated summary slide deck (deck.json plus HyperFrames sources) for a repository or feature from live files and CLI output. Invoke through lotan-video; not for tutorials, rendering or prose docs.
disable-model-invocation: true
---

# Video summary — research a subject, write the deck

<when-to-use>

[`lotan-video`](./lotan-video.md) classified the request as a summary of a
repository or feature and the host preflight passed.

</when-to-use>

<inputs>

- The subject, the audience, and the output directory (`docs/videos/<slug>/`).
- Optional duration bounds; default 180 to 420 seconds in total.

</inputs>

<workflow>

1. **Research from live sources.** Read the real files, specs and docs for the
   subject, and run the CLI commands you intend to show. Keep each command with
   its verbatim output and a one-line provenance note.
2. **Outline** five beats: problem or hook; how you use it; an animated sample
   demo; architecture and highlights; closing summary. Add slides only to fit
   the duration bounds.
3. **Write `deck.json`** to the schema in `<outputs>`, one narration paragraph
   per slide, at most 45 spoken words and 6 on-screen lines each. Follow the
   [deck spec](./lotan-video/references/deck-spec-and-theme.md) for theme
   tokens and animation patterns.
4. **Write the HyperFrames sources** (`index.html`, `styles.css`,
   `slides/*.js`) with simulated terminals and UI mockups built from the
   captured output, never edited to look better.
5. **Check before handing off:** every slide has a `visual_kind`, ids are
   unique, and estimated duration (about 150 words per minute) sits inside the
   bounds.
6. **Hand off** to [`lotan-video-render`](./lotan-video-render.md) with the
   deck path.

</workflow>

<outputs>

`deck.json` with `title`, `mode: "summary"`, `fps: 30`, `width: 1920`,
`height: 1080`, `theme` (a string: `"dark-technical"` unless the requester
names another), `voice`, `padding_s` and `slides[]`. Each slide has
`id` (unique, `[A-Za-z0-9][A-Za-z0-9_-]*`), `title`, `narration`,
`visual_kind` (`title`, `bullets`, `terminal-demo`, `ui-mockup`, `diagram` or
`checkpoint`), `min_duration_s`, optional `padding_s`, and `audio_path` and
`duration_s` both `null` until rendering sets them.

</outputs>

<stop-conditions>

- A command cannot be run or its output verified: drop the claim or stop at
  that slide; never invent a flag, output line or feature.
- The subject is too thin for the duration bounds: report the shortfall instead
  of padding with filler.
- The deck would fall outside the duration bounds after two outline passes:
  report the estimate and ask whether to change scope.

</stop-conditions>

<references>

- [Deck spec and theme](./lotan-video/references/deck-spec-and-theme.md): full
  schema, theme tokens and animation patterns.
- [`lotan-video-render`](./lotan-video-render.md): the next step.

</references>
