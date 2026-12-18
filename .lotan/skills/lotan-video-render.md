---
name: lotan-video-render
description: Render a deck.json into a mastered MP4 with synchronized voiceover, SRT/VTT captions and automated plus visual QA. Invoke through lotan-video; not for authoring decks, prose docs or live recordings.
disable-model-invocation: true
---

# Video render — voiceover, render, master, QA

<when-to-use>

[`lotan-video`](./lotan-video.md), the summary skill or the tutorial skill hands
over a finished `deck.json` and HyperFrames sources to turn into video.

</when-to-use>

<inputs>

- The deck directory holding `deck.json`, `index.html`, `styles.css` and
  `slides/`.
- Voice engine (default `auto`: Kokoro, then Piper); `elevenlabs` only on
  explicit request, with `ELEVENLABS_API_KEY` in the environment.
- Duration bounds; default 180 to 420 seconds.

</inputs>

<workflow>

Run the helper scripts with an explicit interpreter, from this skill's
`scripts/` directory (in a checkout: `.lotan/skills/lotan-video-render/scripts/`);
they carry no execute bit.

1. **Preflight** with the [toolchain reference](./lotan-video-render/references/toolchain-and-docker.md);
   stop on any missing tool with its install hint.
2. **Synthesize narration:**
   `uv run --with kokoro-onnx --with soundfile python3 <scripts>/tts_synthesize.py --manifest <deck>/deck.json --out-dir <deck>/audio --captions-dir <deck> --sync-manifest [--engine auto|kokoro|piper|elevenlabs]`.
   For a stdlib-only timing estimate, re-run with `--dry-run` and without
   `--sync-manifest` (the two conflict), writing to a scratch dir
   (`--out-dir <deck>/tmp`, no `--captions-dir`) so committed captions stay
   intact. Exit 2 is a usage error, bad manifest, or missing tool, engine or
   secret: report it.
3. **Sync the composition** to the measured spans in `audio-manifest.json`; each
   slide lasts `max(min_duration_s, duration_s + padding_s)`.
4. **Lint and render:** `npx hyperframes lint`, then `npx hyperframes render`
   to a raw MP4. Fix lint errors before rendering.
5. **Master and gate:**
   `python3 <scripts>/video_qa.py --input <raw.mp4> --manifest <deck>/deck.json --normalize-out <deck>/<slug>.mp4 --contact-sheet <deck>/qa.png --captions-dir <deck> --min-duration-s <N> --max-duration-s <N> --json`.
   Exit 1 names the failed check in `checks[]`; fix its cause and re-run.
6. **Review the contact sheet** with an image read against the
   [QA rubric](./lotan-video-render/references/qa-rubric.md). Fix defects in the
   HyperFrames sources and repeat steps 3 to 6, at most 3 times.
7. **Report** output paths, measured duration and loudness, contact-sheet
   findings, and the exact commands that reproduce the render. Leave `audio/`,
   `frames/`, `tmp/` and `node_modules/` untracked.

</workflow>

<outputs>

The mastered `<slug>.mp4` (H.264/AAC, 1920x1080, 30 fps, -16 LUFS), `captions.srt`,
`captions.vtt`, the synced `deck.json` and `audio-manifest.json`.

</outputs>

<stop-conditions>

- `ffmpeg`, `ffprobe`, `node`, `npx`, `uv` or a Chromium is missing: report the
  install step and stop; never fake a render.
- `--engine elevenlabs` without `ELEVENLABS_API_KEY`, or a failed request: stop
  and report; never fall back to a local engine, and never print the key.
- Defects remain after 3 fix-and-rerender passes: report them with slide ids
  and the last contact-sheet path; do not ship the render.
- A hard gate fails and its fix would widen a tolerance: fix the render instead.

</stop-conditions>

<references>

- [Toolchain and Docker](./lotan-video-render/references/toolchain-and-docker.md):
  preflight, install hints, voice engines and an optional hermetic container.
- [QA rubric](./lotan-video-render/references/qa-rubric.md): hard gates, visual
  review checklist and the fix loop.
- [`tts_synthesize.py`](./lotan-video-render/scripts/tts_synthesize.py):
  per-slide voiceover, `audio-manifest.json` and captions.
- [`video_qa.py`](./lotan-video-render/scripts/video_qa.py): loudness mastering,
  `ffprobe` checks, caption validation and contact sheet.
- [Deck spec and theme](./lotan-video/references/deck-spec-and-theme.md): the
  `deck.json` contract this skill consumes.

</references>
