# QA rubric

Two layers, in order: hard automated gates, then multimodal visual review of the
contact sheet. Do not start visual review until every hard gate passes.

## Hard gates

| # | Gate | Command or source | Pass |
|---|---|---|---|
| 1 | HyperFrames lint | `npx hyperframes lint` | exit 0 |
| 2 | Video stream | `video_qa.py` (`ffprobe`) | present |
| 3 | Audio stream | `video_qa.py` | present |
| 4 | Resolution | `video_qa.py` | `1920x1080` |
| 5 | Aspect ratio | `video_qa.py` | 16:9 within 0.01 |
| 6 | Frame rate | `video_qa.py` | 30 fps +/- 0.5 |
| 7 | Duration | `video_qa.py --min-duration-s --max-duration-s` | summary 180 to 420 s |
| 8 | Non-silent audio | `volumedetect` | mean volume above -50 dB |
| 9 | Loudness | `loudnorm` analysis | -16 LUFS +/- 1.5 LU |
| 10 | Captions | `--captions-dir` | `captions.srt` and `captions.vtt` non-empty, valid cues |

Typical invocation:

```bash
python3 scripts/video_qa.py --input raw.mp4 --manifest deck.json \
  --normalize-out final.mp4 --contact-sheet qa.png \
  --captions-dir . --min-duration-s 180 --max-duration-s 420 --json
```

Exit 0 means every gate passed, 1 a gate failed (read `checks[]` in the JSON
report), 2 a missing tool or bad input. Fix the cause of the first failed gate
and re-run; a failed loudness gate on an un-normalized render means pass
`--normalize-out`, not widen the tolerance. Tutorials set their own duration
bounds from the deck, not the summary default.

## Visual review

Open the contact sheet PNG (one midpoint frame per slide, labelled with slide
order and id) and inspect it with an image-capable read. Check each slide for:

1. **Clipping or overflow.** Text touching or crossing the 64px safe area, cut
   terminal lines, scrollbars, or truncated headings.
2. **Overlap.** Callouts, pills, or captions covering content.
3. **Legibility.** Body text at least 36px and terminal text at least 26px at
   1080p; contrast against the background obviously strong.
4. **Hierarchy and alignment.** One clear focal element per slide; consistent
   margins and grid.
5. **Terminal and UI readability.** Commands and output fully visible at the
   frame sampled, with no unexplained blank panels.
6. **Narrative progression.** Slide order matches the script: hook, usage, demo,
   highlights, close; no duplicated or empty slides.

Contact-sheet frames are midpoints, so animations mid-flight may look partial.
If a slide looks wrong only because of timing, extract a frame at another time
with `ffmpeg -ss <t> -i final.mp4 -frames:v 1 frame.png` before editing.

## Fix loop

Record each defect as `slide id: problem`. Fix the HyperFrames source, re-render,
re-run the hard gates, and re-inspect a new contact sheet. At most **3**
fix-and-rerender iterations. If defects remain after the third, stop and report
the remaining defects with slide ids and the last contact-sheet path; do not
ship a render with known clipping or overlap.
