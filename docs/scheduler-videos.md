# Scheduler: video generation

> Detailed reference linked from [`scheduler.md`](./scheduler.md), the canonical overview.

Narrated technical videos (repository overviews and action tutorials) are
produced from code, not screen recordings: a JSON slide deck becomes
synchronized voiceover, a HyperFrames HTML/CSS/GSAP composition, an MP4
mastered to broadcast loudness, and captions, then `ffprobe` and a contact sheet
validate the result. This page is the companion reference for that pipeline and
for the two helper scripts it relies on. The `video-producer` persona and the
`lotan-video` skill suite drive it; they are on-demand only and are not wired
into `/build` or `/research`.

## Where the pieces live

| Path | Role |
|---|---|
| `.lotan/skills/lotan-video/references/deck-spec-and-theme.md` | The `deck.json` schema, dark-mode theme tokens and HyperFrames animation patterns |
| `.lotan/skills/lotan-video-render/references/toolchain-and-docker.md` | Host preflight, install hints, voice-model setup, optional Docker recipe |
| `.lotan/skills/lotan-video-render/references/qa-rubric.md` | Hard gates and the multimodal visual-review rubric |
| `.lotan/skills/lotan-video-render/scripts/tts_synthesize.py` | Voice synthesis, timing manifest and captions |
| `.lotan/skills/lotan-video-render/scripts/video_qa.py` | Loudness mastering, `ffprobe` validation and contact sheet |
| `docs/videos/<slug>/` | A video's reproducible source; the final MP4 is tracked through Git LFS |

The render-owned references and scripts sit beside `lotan-video-render` so an
isolated skill eval materializes them with that skill. The skill payload archive
normalizes every entry to mode `0644`, so run the scripts with an explicit
interpreter (`python3 <script>` or `uv run <script>`), never as `./script`.

## Pipeline

```text
deck.json ─► tts_synthesize.py ─► audio/<id>.wav, audio-manifest.json, captions.srt/.vtt
          └► HyperFrames composition (index.html + slides/*.js, timed from audio-manifest.json)
                 └► npx hyperframes lint ─► npx hyperframes render ─► raw.mp4
                        └► video_qa.py (loudnorm, ffprobe gates, contact sheet) ─► final.mp4 + qa.png
                               └► visual review of qa.png, at most 3 fix-and-rerender loops
```

## Modular slide-deck rendering

A video is a list of slides in `deck.json`. Each slide carries its narration, a
`visual_kind` (`title`, `bullets`, `terminal-demo`, `ui-mockup`, `diagram` or
`checkpoint`), a `min_duration_s` floor and an optional `padding_s`. Keeping the
deck the single source of truth makes the work modular: narration, timing,
captions, composition and QA all read the same file, and any one slide can be
reworded and re-rendered without touching the rest.

A slide stays on screen for `max(min_duration_s, duration_s + padding_s)` seconds,
where `duration_s` is the measured length of its audio. `tts_synthesize.py`
accumulates those spans into start and end offsets in `audio-manifest.json`,
`video_qa.py` samples each slide's midpoint from the same rule, and the
composition must place its tweens on the same offsets. Never hand-estimate
timings. Overviews run 3 to 7 minutes; the default theme is dark, 16:9, 1920x1080
at 30 fps. The full schema and theme tokens are in `deck-spec-and-theme.md`.

## HyperFrames composition

HyperFrames renders an HTML5 page to video by seeking a paused GSAP timeline
frame by frame in headless Chromium, so the composition is deterministic when
every animation is a pure function of timeline time. Do not use `setTimeout`,
`Date.now()`, `Math.random()` or network fetches in a slide.

- **Slides** are absolutely positioned sections faded in and out at the offsets
  from `audio-manifest.json`.
- **Simulated terminals** type each command with a counter tween and reveal its
  output line by line. The text is copied from a real run in this repository;
  a command or output that cannot be run is not shown. This is why there are no
  screen recordings: they are fragile, unreviewable and cannot be regenerated.
- **Simulated UI** (dashboards, status pills, a bead moving between states) is
  built from the theme tokens and real artifacts such as bead titles and
  `lotan status` fields.
- **Callouts and diagrams** are `<mark>` highlights and inline SVG.

`npx hyperframes lint` must exit 0 before `npx hyperframes render`. The host
needs Node, `npx`, FFmpeg and a Chromium (a Playwright cache is reused when
present). The render step is deliberately outside the helper scripts.

## Voice synthesis: `tts_synthesize.py`

```text
python3 tts_synthesize.py --manifest deck.json --out-dir audio
    [--engine auto|kokoro|piper|elevenlabs] [--voice ID] [--captions-dir DIR]
    [--sync-manifest] [--dry-run]
    [--kokoro-model F] [--kokoro-voices F] [--piper-model F] [--speed X]
```

| Engine | Runtime | Selection |
|---|---|---|
| Kokoro ONNX | `kokoro-onnx`, `soundfile`, `onnxruntime` Python modules plus model and voices files (`--kokoro-model`/`--kokoro-voices` or `KOKORO_MODEL`/`KOKORO_VOICES`, default `~/.cache/kokoro-onnx/`) | first choice under `auto` |
| Piper | `piper` binary on `PATH` plus a `.onnx` voice (`--piper-model` or `PIPER_MODEL`) | fallback under `auto` |
| ElevenLabs | `ELEVENLABS_API_KEY` in the environment; voice id from `--voice` or `deck.json` | only with explicit `--engine elevenlabs` |

`auto` fails with both reasons when neither local engine works. An explicit
`kokoro` or `piper` runs only that engine. ElevenLabs never silently downgrades:
a missing key exits 2 and a failed request exits 1, and the key is never
printed or logged. Third-party modules are imported lazily, so
`python3 tts_synthesize.py --help` and `--dry-run` need only the standard
library; run a real Kokoro synthesis with
`uv run --with kokoro-onnx --with soundfile python3 tts_synthesize.py ...`.

Outputs, all in `--out-dir` unless noted:

- `<slide-id>.wav`: mono 16-bit PCM per slide. Level is not normalized here;
  `video_qa.py` masters the final mix.
- `audio-manifest.json`: engine, total duration, and per slide the measured
  `duration_s`, `padding_s`, `start_s` and `end_s`.
- `captions.srt` and `captions.vtt` (in `--captions-dir` when given): narration
  split into sentence-sized cues of at most 84 characters, timed across each
  slide's spoken span in proportion to cue length.
- With `--sync-manifest`, `audio_path` and `duration_s` written back into
  `deck.json` (rejected with `--dry-run`, which writes no audio).

`--dry-run` estimates durations at 150 words per minute and is for checking the
manifest and caption layout, not for a final render.

Exit codes: `0` success, `1` synthesis failure (engine error, HTTP failure),
`2` usage error, invalid manifest, or a missing engine, binary or secret.

## Validation: `video_qa.py`

```text
python3 video_qa.py --input raw.mp4 [--manifest deck.json]
    [--normalize-out final.mp4] [--contact-sheet qa.png] [--captions-dir DIR]
    [--min-duration-s 180] [--max-duration-s 420]
    [--width 1920] [--height 1080] [--fps 30] [--json]
```

It requires `ffmpeg` and `ffprobe` on `PATH` and exits 2 with an install hint
when either is missing. With `--normalize-out` it runs a two-pass `loudnorm`
(`I=-16`, `TP=-1.5`, `LRA=11`), copying the H.264 video stream and re-encoding
audio to AAC with `+faststart`, and then checks the mastered file. It probes
with `ffprobe -print_format json -show_format -show_streams`, measures audio
with `volumedetect` and a `loudnorm` analysis, and reports one entry per check:

| Check | Pass condition |
|---|---|
| `video_stream`, `audio_stream` | both present |
| `resolution` | `--width` x `--height` (1920x1080) |
| `aspect_ratio` | 16:9 within 0.01 |
| `frame_rate` | `--fps` +/- 0.5 |
| `duration` | between `--min-duration-s` and `--max-duration-s` |
| `audio_not_silent` | mean volume above -50 dB |
| `loudness` | integrated -16 LUFS +/- 1.5 LU |
| `captions.srt`, `captions.vtt` | present, non-empty, valid cue syntax (with `--captions-dir`) |

With `--contact-sheet` (which needs `--manifest` with measured `duration_s`
values) it extracts one midpoint frame per slide, labels it with the slide order
and id when FFmpeg has `drawtext` (otherwise unlabelled), and tiles the frames
four across into one PNG for visual review.

`--json` prints `{passed, input, normalized, checks[], metrics, contact_sheet}`;
without it a PASS/FAIL line per check is printed. Exit codes: `0` every check
passed, `1` a check failed (including a file `ffprobe` cannot read), `2` usage
error or a missing tool or input. Controlled failures print one `error:` line to
stderr, never a traceback.

## Hermetic rendering

The host needs FFmpeg, Node, `uv`, a Chromium and, for the final MP4,
`git-lfs`. When FFmpeg or a browser is missing, `toolchain-and-docker.md` carries
a Dockerfile recipe (Node, Python/`uv`, FFmpeg, Chromium) and the matching
`docker run` that runs the scripts against a mounted checkout. No binaries,
voice models or `node_modules/` are committed or shipped in the payload.

## Related

- [Scheduler reference](./scheduler.md) — overview and the detailed references
- [Agent tooling](./agent-tooling.md) — personas, skills and the tier ladder
- [Bundled asset payload](./scheduler-payload.md) — why scripts run via an explicit interpreter
- [Testing policy](./testing.md)
