---
name: lotan-video
description: Load when asked to make a narrated slide-deck video that summarizes a repository or feature, teaches a declared task step by step, or renders an existing deck to MP4. Not for writing prose docs, editing application code, or capturing live screen recordings.
---

# Video — route slide-deck video work

Router for the video suite. Its siblings are hidden from the skill index; load
only the one the current intent needs. Links resolve relative to this file,
wherever it is installed (repository or home).

<when-to-use>

A request for a narrated, captioned slide-deck video: a summary of a repository
or feature, a tutorial for one named user action, or a render of a deck that
already exists. Do not load it for a written document, a code change, or a
recording of a live screen.

</when-to-use>

<inputs>

- The subject (repository, feature or target action) and the audience.
- The output directory; default `docs/videos/<slug>/`.
- Optional duration bounds and the voice engine; default engine is local, with
  ElevenLabs only when the requester names it.

</inputs>

<workflow>

1. **Classify** the intent:
   - summary of a repository or feature: [summary](./lotan-video-summary.md);
   - step-by-step walkthrough of a declared action: [tutorial](./lotan-video-tutorial.md);
   - an existing `deck.json` to turn into MP4: [render](./lotan-video-render.md).
2. **Preflight the host before authoring.** Run the checks in the render
   skill's [toolchain reference](./lotan-video-render/references/toolchain-and-docker.md)
   by running each probe, not just finding it on PATH: `ffmpeg -version`,
   `ffprobe -version`, `node -v`, `npx --version`, `uv --version` and a
   Chromium. Report every missing or failing tool at once with its install
   command, and stop.
3. **Author, then render.** Load the summary or tutorial sibling to produce
   `deck.json` and the HyperFrames sources, then load the render sibling on that
   deck. Load one sibling at a time; render-only requests skip authoring.
4. **Hand back** the output paths, duration, QA verdict and the commands that
   reproduce the render.

</workflow>

<stop-conditions>

- The subject or target action is missing or ambiguous: ask once for it; do not
  guess a product fact or a command.
- A host tool or a required secret is missing: report the install or
  provisioning step and stop; never fake output or switch voice engine silently.
- A sibling this file links is missing: the install is damaged. Report it and
  repair the same scope (`lotan verify`, then `lotan update --assets-only`, with
  `--user` for the home install).

</stop-conditions>

<references>

- [Deck spec and theme](./lotan-video/references/deck-spec-and-theme.md): the
  `deck.json` schema, theme tokens and HyperFrames animation patterns every
  sibling shares.

</references>
