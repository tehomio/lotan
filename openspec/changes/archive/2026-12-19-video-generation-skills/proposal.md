# Video Generation Persona, Modular Skill Suite, and Lotan Overview Video

## Problem

Lotan currently has no repeatable, code-driven capability for producing narrated technical videos (repository overviews or action-oriented tutorials):

1. **No video production workflow or toolchain contract exists.** Producing high-signal technical slide-deck videos requires coordinating narrative scripting, neural TTS voiceover timing, programmatic motion-graphics rendering, loudness normalization, synchronized captions, and multimodal visual QA. Ad-hoc agent runs either rely on fragile live screen recordings or skip audio/visual verification.
2. **No multimodal quality floor exists for visual QA personas.** Evaluating rendered keyframes for text clipping, layout overflow, contrast defects, and pacing requires a `capable`-tier (or higher) model. Today `internal/adapters/orchestrator_floor.go` guards only `build-orchestrator` against sharing a mechanical persona's model; nothing prevents a repository or local tier override from silently downgrading a video-production persona to `balanced` or `efficient`.
3. **No Git LFS or reproducible video source convention exists.** `tehomio/lotan` lacks `.gitattributes` Git LFS tracking for rendered MP4 deliverables and lacks a canonical 3–7 minute overview video demonstrating how operators interact with Lotan and its core capabilities.

## Scope

### In scope
- Add a mechanical Go minimum-tier floor guard in `internal/adapters/` (paired with an `AgyTier` accessor in `internal/tiers/` and wired into `internal/adapters`, `internal/personalint`, `internal/personaaudit`, and `internal/activation`) preventing `video-producer` from being bound below `capable` across providers and harnesses, plus fixture `bin/` `PATH` prepending (refusing `bin/pi`) in `internal/evalcore/runner_pi.go` (if not already present from `lotan-t51w`) so mocked-CLI skill evals run standalone on `main`.
- Author a dedicated core persona `video-producer` (`capable` tier, `high` effort) in `.lotan/personas/video-producer.md` and register it in `.lotan/adapters/{adapter,tiers,agy-tiers}.toml` with rendered Pi and Agy adapters.
- Author a modular 4-skill suite following the `lotan-skill-author` router + hidden-sibling pattern: advertised router `lotan-video` (owning shared `references/deck-spec-and-theme.md`) and hidden sub-skills `lotan-video-summary`, `lotan-video-tutorial`, and `lotan-video-render` (colocating render references `toolchain-and-docker.md`, `qa-rubric.md` and explicit-interpreter Python helper scripts `tts_synthesize.py`, `video_qa.py` under `.lotan/skills/lotan-video-render/{references,scripts}/` so isolated `lotan skill eval` runs materialize them).
- Ship complete `lotan-t51w`-compatible behavioral test suites (`evals/evals.json`, mocked CLI `bin/` shims, std-lib Python code graders, and offline deterministic `tests/test_*.py` contract tests) for all 4 skills, verified with `lotan skill test`, `lotan skill standards`, and model-invoking `lotan skill eval`.
- Configure Git LFS (`.gitattributes`) for `docs/videos/**/*.mp4` and `.gitignore` exclusions for transient render artifacts, then produce and verify the reproducible 3–7 minute Lotan overview video under `docs/videos/lotan-overview/` (source deck + Git LFS-tracked `docs/videos/lotan-overview/lotan-overview.mp4`).

### Out of scope
- Adding `.agents/lifecycle.toml` schema keys or wiring video generation into `/build` or `/research` workflow formulas.
- Bundling `ffmpeg`, `ffprobe`, voice model weights, Chromium, or `node_modules/` inside `payload.tar.gz`.
- Live screen recording or desktop GUI capture (all terminal/UI demos are rendered programmatically in HyperFrames HTML/CSS/GSAP from real CLI outputs).
- Writing prose-matching or static config-inventory tests prohibited by `docs/testing.md`.

## Settled decisions

1. **Video rendering stack:** HyperFrames (`heygen-com/hyperframes`, Apache 2.0, HTML/CSS/JS + GSAP + headless Chrome) paired with FFmpeg/ffprobe for audio loudness normalization (`-16 LUFS`), duration/stream probing, and keyframe contact-sheet extraction for visual QA.
2. **Persona & model floor:** Dedicated core persona `video-producer` bound to `tier = "capable"` (`claude-opus-5-5` / `gemini-4-neon` high) in `.lotan/adapters/tiers.toml` and `.lotan/adapters/agy-tiers.toml`, backed by a mechanical Go floor guard in `internal/adapters/` preventing accidental downgrade below `capable`.
3. **Skill topology & naming:** Router + hidden sub-skills matching the `lotan-skill-author` pattern: one advertised entry-point router (`lotan-video`) dispatching to focused hidden skills (`lotan-video-summary` for project/feature summaries, `lotan-video-tutorial` for user-declared action tutorials, and `lotan-video-render` for TTS narration, HyperFrames lint/render, FFmpeg mastering, and visual/technical QA).
4. **Voiceover / TTS posture:** Local neural TTS primary using Kokoro ONNX (via `uv`/Python) as default with Piper ONNX offline fallback (100% free and reproducible offline), plus opt-in ElevenLabs studio upgrade when `ELEVENLABS_API_KEY` is configured (with optional Vault retrieval guidance; never silently downgrades when ElevenLabs is explicitly requested).
5. **External toolchain provisioning:** Host-native default (`npx hyperframes` + `uv` TTS + fail-fast preflight check for system `ffmpeg`/`ffprobe` with actionable install hints) plus an optional Dockerfile recipe in skill references for hermetic headless/CI rendering. No large binaries, voice models, or `node_modules/` in `payload.tar.gz`.
6. **Visual style & demonstrations:** Slide-deck presentation format (default dark-mode technical aesthetic, 16:9 1080p 30fps, synchronized SRT/VTT captions, `-16 LUFS` audio) using animated simulated terminal and UI mockups built natively in HyperFrames HTML/CSS/GSAP and grounded in real repository CLI commands/outputs (no fragile screen recordings).
7. **Behavioral testing (`lotan-t51w` compatibility):** Every skill in the suite ships with `evals/evals.json`, deterministic fixture `bin/` shims (for `npx`, `ffmpeg`, `ffprobe`, `uv`, etc.), std-lib Python graders, and offline `tests/test_*.py` contract tests, verified via `lotan skill test`, `lotan skill standards`, and model-invoking `lotan skill eval`.
8. **Deliverable & Git LFS hygiene:** Reproducible source deck for the 3–7 minute Lotan overview tracked in `docs/videos/lotan-overview/` (HTML/CSS/JS/narration manifest/captions only; `node_modules/`, intermediate audio/frames gitignored), with the final rendered MP4 (`docs/videos/lotan-overview/lotan-overview.mp4`) tracked via Git LFS (`.gitattributes`), generated and verified during the epic's acceptance task.
9. **Scope boundary:** On-demand persona and skills only; no `.agents/lifecycle.toml` schema or `/build` workflow integration changes.

## Live evidence

Read-only host probe performed on the target Linux workstation before design:
- **Compute:** 32 CPU cores, 31 GiB RAM, CPU-only (no GPU).
- **Present on host:** `node` 24, `npx`, `bun`, `uv`, `python3`, `docker`, `vault`, `git-lfs` 3.0.2, and cached Playwright Chromium.
- **Absent on host / repository:** `ffmpeg`, `ffprobe`, local TTS runtime/models, `ELEVENLABS_API_KEY` in environment, and repository `.gitattributes`.

## Affected Specifications and Documentation

- **Specs:** `lotan/tiers` (minimum tier floor `capable` for `video-producer` enforced mechanically across adapter render, persona lint, and profile activation).
- **Go packages:** `internal/tiers/agy.go`, `internal/adapters/persona_floor.go`, `internal/adapters/render.go`, `internal/personalint/owned.go`, `internal/personaaudit/audit.go`, `internal/activation/render.go`, `internal/evalcore/runner_pi.go`.
- **Personas & manifests:** `.lotan/personas/video-producer.md`, `.lotan/adapters/adapter.toml`, `.lotan/adapters/tiers.toml`, `.lotan/adapters/agy-tiers.toml`, rendered `.agents/agents/video-producer.md` and `.lotan/agy-agents/agy-video-producer.md`.
- **Skills, references, scripts & behavioral test suites:** `.lotan/skills/lotan-video.md`, `.lotan/skills/lotan-video-summary.md`, `.lotan/skills/lotan-video-tutorial.md`, `.lotan/skills/lotan-video-render.md`, `.lotan/skills/lotan-video/references/deck-spec-and-theme.md`, `.lotan/skills/lotan-video-render/{references,scripts}/*`, `.lotan/skills/lotan-video*/{evals,tests}/**`, rendered `.agents/skills/lotan-video*/SKILL.md`.
- **Deliverable & repository hygiene:** `.gitattributes`, `.gitignore`, `docs/README.md`, `docs/videos/lotan-overview/**` (source deck + Git LFS-tracked `lotan-overview.mp4`), `openspec/specs/lotan/README.md`.
