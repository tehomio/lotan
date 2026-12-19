# Deck spec and theme

Shared contract for every `lotan-video*` skill: the `deck.json` manifest, the
default dark-mode theme, and the HyperFrames animation patterns for simulated
terminals and UI mockups. Slide-deck videos only; no live screen recording.

## `deck.json`

```json
{
  "title": "Lotan overview",
  "mode": "summary",
  "fps": 30,
  "width": 1920,
  "height": 1080,
  "theme": "dark-technical",
  "voice": "af_heart",
  "padding_s": 0.5,
  "slides": [
    {
      "id": "hook",
      "title": "One scheduler, many agents",
      "narration": "Lotan runs your backlog as a fleet of isolated agent sessions.",
      "visual_kind": "title",
      "min_duration_s": 6,
      "padding_s": 0.5,
      "audio_path": null,
      "duration_s": null
    }
  ]
}
```

| Field | Type | Rule |
|---|---|---|
| `title` | string | Required. |
| `mode` | `"summary"` \| `"tutorial"` | Required. |
| `fps`, `width`, `height` | number | Fixed at `30`, `1920`, `1080`; `video_qa.py` enforces them. |
| `theme` | string | `"dark-technical"` unless the requester names another. |
| `voice` | string | Engine voice id; `--voice` overrides it. |
| `padding_s` | number >= 0 | Deck-wide silence after each slide's audio (default `0.5`). |
| `slides[]` | array | Required, non-empty; order is playback order. |
| `slides[].id` | string | Unique, `[A-Za-z0-9][A-Za-z0-9_-]*`; becomes the WAV file name. |
| `slides[].title` | string | On-screen heading. |
| `slides[].narration` | string | Non-empty spoken text. Plain sentences, no markup. |
| `slides[].visual_kind` | enum | `title` \| `bullets` \| `terminal-demo` \| `ui-mockup` \| `diagram` \| `checkpoint`. |
| `slides[].min_duration_s` | number >= 0 | Floor for how long the slide stays up. |
| `slides[].padding_s` | number >= 0 | Per-slide override of the deck padding. |
| `slides[].audio_path` | string \| null | Set by `tts_synthesize.py --sync-manifest`; `null` before synthesis. |
| `slides[].duration_s` | number \| null | Measured audio length, set by `--sync-manifest`. |

A slide stays on screen for `max(min_duration_s, duration_s + padding_s)`
seconds. `tts_synthesize.py` (cumulative start/end offsets, captions) and
`video_qa.py` (contact-sheet midpoints) share this rule, so the HyperFrames
timeline must use the same spans: read them from `audio-manifest.json`, never
guess.

Overview length is 3 to 7 minutes in total. Keep each slide at or under 45
spoken words and 6 on-screen lines.

## Theme tokens

| Token | Value |
|---|---|
| `--bg` | `#0b0f14` |
| `--surface` | `#131a22` |
| `--border` | `#243040` |
| `--fg` | `#e6edf3` (contrast on `--bg` well above 7:1) |
| `--muted` | `#9fb0c3` |
| `--accent` | `#58a6ff` |
| `--ok` / `--warn` / `--err` | `#3fb950` / `#d29922` / `#f85149` |
| Sans | `Inter, system-ui, sans-serif`; title 72px, heading 48px, body 36px |
| Mono | `JetBrains Mono, ui-monospace, monospace`; terminal 30px, minimum 26px |
| Safe area | 64px margin on all sides; nothing but the background touches it |
| Density | at most 6 lines or 45 words per slide; terminal blocks at most 12 lines of 64 columns |

Use only web-safe fallbacks for fonts that are not installed in the render
container, and check the contact sheet for fallback reflow.

## HyperFrames and GSAP patterns

Compose with plain HTML/CSS and a single paused GSAP timeline that HyperFrames
seeks frame by frame. Every animation must be a pure function of timeline time:
no `setTimeout`, no `Date.now()`, no `Math.random()`, no network fetches.

- **Slide timeline.** One `<section data-slide="<id>">` per slide, absolutely
  positioned, `opacity: 0` by default. Add a 0.3s fade in at the slide's start
  offset and a 0.3s fade out at its end offset from `audio-manifest.json`.
- **Typed command.** Reveal the command one character at a time with a tween
  on a counter (`gsap.to(state, { n: cmd.length, duration: cmd.length / 28,
  ease: "none", onUpdate })`), writing `cmd.slice(0, Math.floor(state.n))`.
  Show a blinking caret with a `steps(1)` tween, not CSS time.
- **Stdout reveal.** After the command, reveal output lines with a 0.12s
  stagger. Output text is copied verbatim from a real run of the command in
  this repository; keep the command and a one-line provenance note (for
  example `lotan status --json`) in the deck's notes. Trim long output with an
  explicit `...` line, never by editing the text.
- **Callout highlight.** Wrap the interesting token in a `<mark>` and tween a
  background and a 2px outline in `--accent`, with an arrow label pinned to the
  mark. One callout at a time.
- **UI mockup.** Build panels from the same tokens: a header, a card grid, and
  status pills in `--ok`/`--warn`/`--err`. Drive state changes (a bead moving
  from `open` to `in_progress` to `closed`) with tweens at timestamps that line
  up with the narration. Mockup data comes from real repository artifacts
  (bead titles, `lotan status` fields), never invented.
- **Diagram.** Inline SVG; nodes fade in in narration order, edges draw with a
  `strokeDashoffset` tween.

Never fabricate a command, flag, or output. If a real run is impossible in the
render environment, say so in the slide's notes and stop at that slide instead
of inventing text.

## Layout

```text
docs/videos/<slug>/
  deck.json  index.html  styles.css  slides/*.js
  captions.srt  captions.vtt  <slug>.mp4
  audio/ frames/ tmp/ node_modules/   (gitignored, regenerated)
```
