# Design: Video Generation Persona, Modular Skill Suite, and Lotan Overview Video

## Context & Grounding

- **Existing floor & tier ladder (`internal/adapters/`, `internal/tiers/`, `internal/personalint/`, `internal/activation/`):**
  - `internal/adapters/orchestrator_floor.go:11-81` guards `build-orchestrator` by requiring its resolved route to differ from `workflow-mechanic` and `release-mechanic`. It is enforced at adapter render (`internal/adapters/render.go:270`), persona lint (`internal/personalint/owned.go:163-191`, mapped to `manifest-and-tier-parity` in `internal/personaaudit/audit.go:178`), and profile activation (`internal/activation/render.go:111-149`).
  - `.lotan/adapters/tiers.toml:12-34` defines four tiers (`frontier`, `capable`, `balanced`, `efficient`) across `anthropic` and `google-ai-ultra`. Notably, on `google-ai-ultra`, `capable` (`gemini-4-neon`, `high`) and `balanced` (`gemini-4-neon`, `medium`) share the same model ID and differ only by `effort`. A floor check comparing model ID alone would falsely fail `capable` on `google-ai-ultra`; binding comparisons must compare `(Model, Effort)` pairs alongside the tier assignment.
  - `.lotan/adapters/agy-tiers.toml:8-44` maps `frontier`/`capable` named agents to `inherit`, `balanced` to `flash`, and `efficient` to `flash_lite`, and binds CLI families (`gemini`, `claude`) per tier (`internal/tiers/agy.go:303-379`). `tiers.Ladder` currently exposes `AgyBinding(persona, family)` but not `AgyTier(tier, family)`.
- **Owned skill system & payload archive (`internal/skilllint/`, `internal/skillstd/`, `internal/skilltest/`, `internal/payload/archive/`):**
  - `internal/skilllint/owned.go:54-110` discovers every top-level `.lotan/skills/<name>.md` and maps it to `.agents/skills/<name>/SKILL.md`, forwarding `description` and `disable-model-invocation: true` (`internal/adapters/skill.go`).
  - `internal/skilllint/tree.go:213-270` enforces 1-hop `resource-reachability` over `references/`, `scripts/`, and `assets/` under `.lotan/skills/<name>/` (deliberately excluding `evals/` and `tests/`). Meanwhile, `internal/skilleval/plan.go:413-450` (`materializeOwned`) snapshots only the evaluated skill's own companion directory (`.lotan/skills/<o.name>/`) and rewrites `./<o.name>/` links to `./`. Therefore, render-owned references and scripts (`toolchain-and-docker.md`, `qa-rubric.md`, `tts_synthesize.py`, `video_qa.py`) MUST live under `.lotan/skills/lotan-video-render/{references,scripts}/` (matching `.lotan/skills/lotan-supervisor-alerts/references/`) so `lotan-video-render` accesses them directly in isolated eval trials, while `deck-spec-and-theme.md` lives under `.lotan/skills/lotan-video/references/` and `lotan-video-summary`/`lotan-video-tutorial` inline the concise `deck.json` output schema in `<outputs>` to remain self-contained in isolated trials.
  - `internal/payload/archive/archive.go:95` normalizes every archived entry to `EntryMode = 0o644` (exec bits stripped), so all skill helper scripts must be invoked via explicit interpreter (`python3` or `uv run`).
  - `internal/skillstd/evals.go` (`evals/evals.json`, `schema_version: 1`) and `internal/skilltest/` (auto-executing `tests/test_*.py` under scrubbed env) plus single-skill `lotan skill eval prepare|run|score` (`internal/cli/skill_eval_cmd.go:103-197`) are already implemented on `main`. Corpus flags (`--all`, `--filter`, `--affected`, `--parallel`, `--max-cost-usd`), `lotan skill test --require-evals`, `archive.IsSkillTestPath` payload exclusion of `evals/`/`tests/`, and `evalcore.PiRunner` fixture `bin/` `PATH` prepending live on the in-flight `epic/lotan-t51w` (`openspec/changes/skill-test-suite/`). To keep this epic standalone-buildable on `main` without blocking on `lotan-t51w`, `T1` adds fixture `bin/` `PATH` prepending (refusing `bin/pi`, trial `PATH` only, preserving host `PATH` for graders) to `internal/evalcore/runner_pi.go` using the exact `lotan-t51w` contract if not already merged.

## 1. Architecture Overview

```text
User / Requester
   │
   ▼
video-producer persona (tier >= capable; mechanical Go floor guard)
   │
   ▼
lotan-video (advertised router: mode selection + preflight + dispatch)
   ├──► lotan-video-summary  (hidden: repo/feature research -> deck.json + HyperFrames slides)
   ├──► lotan-video-tutorial (hidden: target-action walkthrough -> deck.json + HyperFrames slides)
   └──► lotan-video-render   (hidden: preflight -> tts_synthesize.py -> timing sync
                                      -> npx hyperframes lint/render -> video_qa.py
                                      [-16 LUFS, SRT/VTT, ffprobe, contact sheet]
                                      -> bounded multimodal visual QA loop)
                                         │
                                         ▼
              docs/videos/<slug>/ (reproducible source + Git LFS *.mp4)
```

## 2. `video-producer` Persona & Mechanical Go Model-Floor Guard

### 2.1 Core Persona (`.lotan/personas/video-producer.md`)
- **Structure & standards (`internal/personastd/standards.toml`):** Canonical XML sections `<role>`, `<boundaries>`, `<workflow>`, `<output-contract>`, `<escalation>`, body <= 110 lines, zero prose tier claims (`prose-tier-redundant`) and zero hardcoded model IDs (`model-specific-hack`).
- **Role & authority:**
  - Owns slide-deck video authoring, narration scripting, HyperFrames composition, FFmpeg mastering, and multimodal keyframe visual QA via the `lotan-video` skill family. (Note: `internal/personaaudit/escalation.go:15` treats any backticked token directly following `delegates to` as a persona name; phrase skill use as `"invokes the `lotan-video` skill suite"` rather than `"delegates to `lotan-video`"`.)
  - Never edits application source code, scheduler/hub internals, tests, or general `/docs/` prose outside `docs/videos/` (or the user-specified output directory).
  - Never fabricates CLI commands or outputs; grounds all animated terminal/UI mockups in real repository inspection.
  - Escalates missing/ambiguous product facts to `architect` or `requester`, and missing host toolchain dependencies or secrets (`ELEVENLABS_API_KEY`) to `human`.
- **Manifest registrations:**
  - `.lotan/adapters/adapter.toml`:
    - `[descriptions]` entry for `video-producer` (<= 380 chars, explicit exclusion boundary `"Not for editing application code, scheduler internals, or general docs"`, pairwise Jaccard < 0.50 against all siblings).
    - `[roles]` `video-producer = "author"`.
    - Empty `[persona.pi.video-producer]` table (requires read, write, edit, bash, and image inspection tools).
  - `.lotan/adapters/tiers.toml`: `[personas.video-producer]` with `tier = "capable"` (no effort override, inheriting `capable`'s full `high` effort on `anthropic` and `google-ai-ultra`).
  - `.lotan/adapters/agy-tiers.toml`: `[personas.video-producer.gemini]` (`model = "gemini-4-neon-high"`, `effort = "high"`) and `[personas.video-producer.claude]` (`model = "claude-opus-5-5-high"`, `effort = "high"`); rendered `.lotan/agy-agents/agy-video-producer.md` receives `model: inherit` via `[named_agents] capable = "inherit"`.

### 2.2 Mechanical Go Floor Guard (`internal/adapters/persona_floor.go`)

Keep `internal/adapters/orchestrator_floor.go` (`OrchestratorFloor`, `OrchestratorFloorFor`) unchanged for full backward compatibility, and introduce a declarative sibling validator for minimum-tier floors:

- **`internal/tiers/agy.go`:** Add exported helper `func (l *Ladder) AgyTier(tier, family string) (Binding, bool)` returning the merged `agyTiers[tier][family]` binding when `l.nativeAgy()` is valid.
- **`internal/adapters/persona_floor.go` (new):**
  - Declarative table:
    ```go
    var personaTierFloors = map[string]string{
        "video-producer": "capable",
    }
    var builtInTierRank = map[string]int{
        "efficient": 0,
        "balanced":  1,
        "capable":   2,
        "frontier":  3,
    }
    ```
  - Narrow interfaces satisfied by `*tiers.Ladder` without breaking synthetic test fakes in `internal/activation`:
    ```go
    type TierFloorLadder interface {
        Persona(name string) (tiers.Persona, bool)
        Tier(name string) (map[string]tiers.Binding, bool)
        Providers() []string
    }
    type agyTierFloorLadder interface {
        AgyFamilies() []string
        AgyBinding(name, family string) (tiers.Binding, bool)
        AgyTier(tier, family string) (tiers.Binding, bool)
    }
    ```
  - Exported functions `PersonaTierFloor(l TierFloorLadder, persona string) error` and `ValidatePersonaFloors(l TierFloorLadder) error` (iterates `personaTierFloors` in deterministic sorted key order).
  - **Evaluation rules for `(persona, minTier)` (`video-producer`, `capable`):**
    1. **Absent persona:** If `l.Persona(persona)` returns `(_, false)`, return `nil` (matches `validateOrchestratorFloor` so minimal synthetic fixtures without `video-producer` remain unaffected).
    2. **Tier-rank check:** If `p.Tier` is a built-in tier with `builtInTierRank[p.Tier] < builtInTierRank[minTier]` (i.e., `balanced` or `efficient`), refuse with an error naming `persona`, `p.Tier`, and `minTier` (`"capable"`). `capable` and `frontier` pass.
    3. **Per-provider binding check (blocks escape-hatch, effort-downgrade, and custom-tier bypasses):** For every provider `pv` in `l.Providers()`:
       - Resolve `own, ok := p.Bindings[pv]`. If `!ok || own.Model == ""`, refuse naming `persona` and `pv`.
       - Look up `capB, hasCap := l.Tier(minTier)[pv]` (when `l.Tier(minTier)` exists).
       - For every built-in tier `lt` strictly below `minTier` (`balanced`, `efficient`), if `l.Tier(lt)` defines `lowB` for `pv`:
         - If `!hasCap || lowB.Model != capB.Model` (distinct model IDs across tiers, e.g., `anthropic`'s `claude-sonnet-5-5` vs `claude-opus-5-5`), refuse whenever `own.Model == lowB.Model` regardless of effort (closing escape hatches pairing a lower-tier model with a different effort).
         - If `hasCap && lowB.Model == capB.Model && lowB != capB` (same model ID differentiated by effort, e.g., `google-ai-ultra`'s `gemini-4-neon` `high` vs `medium`), refuse whenever `own == lowB` (exact `(Model, Effort)` match).
         - Refusal errors name `persona`, `pv`, `lt`, and `own.Model`/`own.Effort`.
    4. **Agy companion check:** When `l` implements `agyTierFloorLadder` and `len(l.AgyFamilies()) > 0`, apply the same distinct-model / shared-model-effort lower-tier rule across every family (`gemini`, `claude`) using `AgyBinding(persona, f)` vs `AgyTier("balanced"|"efficient", f)` relative to `AgyTier("capable", f)`.
- **Three enforcement gates:**
  1. `internal/adapters/render.go:270` (`resolveTierBindings`): call `ValidatePersonaFloors(l)` right after `validateOrchestratorFloor(bindings)` — enforces the floor in `Render`, `RenderWithOverride`, `RenderRepo`, `RenderRepoLayered`, `RenderStealth`, `lotan adapters render/check`, and `lotan init/update`.
  2. `internal/personalint/owned.go:167` (`loadRepo`): call `adapters.ValidatePersonaFloors(r.ladder)` right after `orchestratorFloor(r.ladder)` and emit a `SeverityError` finding with rule `"persona-tier-floor"` on `tiers.DefaultPath`; map `"persona-tier-floor"` to `"manifest-and-tier-parity"` in `internal/personaaudit/audit.go:178`.
  3. `internal/activation/render.go:111` (`checkFloor`): when `tl, ok := in.Ladder.(adapters.TierFloorLadder); ok`, call `adapters.ValidatePersonaFloors(tl)` so `lotan activate` refuses downgrades from any of the four tier layers (`Core`, `Global`, `Repo`, `HomeLocal`).

## 3. Skill Suite Design (`lotan-video*`)

### 3.1 Four-Skill Topology (Router + Hidden Sub-Skills)

Every skill uses canonical XML sections (`<when-to-use>`, `<inputs>`, `<workflow>`, `<outputs>`, `<stop-conditions>`, `<references>`), body <= 250 lines, and relative links strictly inside `.lotan/skills/` so repo and home installs resolve identically.

| Skill | Frontmatter Visibility | Responsibility | Sibling / Resource Links |
|---|---|---|---|
| `lotan-video` | Advertised (`description` <= 350 chars, third-person, anti-trigger `"Not for writing prose docs, editing application code, or capturing live screen recordings"`, Jaccard < 0.50 vs existing catalog) | Entry-point router: classifies intent (`summary` vs `tutorial` vs `render-only`), runs host toolchain preflight, dispatches to the matching hidden sibling, and hands off to `lotan-video-render`. | Links all 3 siblings (`./lotan-video-{summary,tutorial,render}.md`) plus `./lotan-video/references/deck-spec-and-theme.md` (1-hop `resource-reachability`). |
| `lotan-video-summary` | `disable-model-invocation: true` | Researches a repository or feature directly from live files/CLI output; authors a 3–7 minute slide-deck `deck.json` (compact schema inlined in `<outputs>` for self-contained isolated evals) + HyperFrames HTML/CSS/JS composition covering problem/hook, how you interact/use it, an animated sample demo, architecture/highlights, and closing summary. | `./lotan-video.md`, `./lotan-video-render.md`, `./lotan-video/references/deck-spec-and-theme.md`. |
| `lotan-video-tutorial` | `disable-model-invocation: true` | Takes a user-declared target action; designs a step-by-step interactive slide-deck tutorial with prerequisites, animated terminal/UI walkthrough steps grounded in real commands/outputs, verification checkpoints, and common failure troubleshooting into `deck.json` (compact schema inlined in `<outputs>`) + HyperFrames slides. | `./lotan-video.md`, `./lotan-video-render.md`, `./lotan-video/references/deck-spec-and-theme.md`. |
| `lotan-video-render` | `disable-model-invocation: true` | Executes fail-fast host preflight (`ffmpeg`, `ffprobe`, `npx`, `uv`, Chromium), synthesizes per-slide voiceover via `<skill-dir>/scripts/tts_synthesize.py` (falling back to `.lotan/skills/lotan-video-render/scripts/tts_synthesize.py` in checkouts), syncs measured audio durations into `deck.json`/HyperFrames composition, runs `npx hyperframes lint` and `npx hyperframes render`, runs `<skill-dir>/scripts/video_qa.py` (`-16 LUFS` mastering, SRT/VTT captions, `ffprobe` hard invariants, keyframe contact-sheet PNG), and runs a bounded multimodal visual QA fix loop (max 3 iterations). | `./lotan-video.md`, `./lotan-video-render/references/toolchain-and-docker.md`, `./lotan-video-render/references/qa-rubric.md`, `./lotan-video-render/scripts/tts_synthesize.py`, `./lotan-video-render/scripts/video_qa.py` (1-hop `resource-reachability` and self-contained eval materialization). |

### 3.2 Companion References (`.lotan/skills/lotan-video/references/` and `.lotan/skills/lotan-video-render/references/`)

1. **`.lotan/skills/lotan-video-render/references/toolchain-and-docker.md`:**
   - Fail-fast preflight checklist (`ffmpeg -version`, `ffprobe -version`, `node -v`, `npx --version`, `uv --version`, Chromium detection reusing Playwright cache when present).
   - Actionable OS install commands (Ubuntu/Debian `apt`, macOS `brew`, `git-lfs`, `uv`) and optional Vault retrieval snippet for `ELEVENLABS_API_KEY` (never prints or logs secret values).
   - Optional self-contained `Dockerfile` recipe (Node 24 + Python/uv + FFmpeg + Chromium + HyperFrames) for hermetic headless/CI rendering.
2. **`.lotan/skills/lotan-video/references/deck-spec-and-theme.md`:**
   - Canonical `deck.json` schema (`title`, `mode`: `"summary"|"tutorial"`, `fps`: `30`, `width`: `1920`, `height`: `1080`, `theme`, `voice`, `slides[]` with `id`, `title`, `narration`, `min_duration_s`, `padding_s`, `audio_path`, `duration_s`, `visual_kind`: `"title"|"bullets"|"terminal-demo"|"ui-mockup"|"diagram"|"checkpoint"`).
   - Default dark-mode technical theme tokens (high-contrast surface/foreground palette, monospace + sans typography scale, 64px safe-area margins, max word/line density ceilings per slide to prevent overflow).
   - HyperFrames + GSAP animation patterns for deterministic simulated terminal sessions (typed commands, realistic stdout reveal, callout highlights) and simulated UI mockups (dashboard panels, live state transitions) grounded in real repository artifacts.
3. **`.lotan/skills/lotan-video-render/references/qa-rubric.md`:**
   - **Hard automated gates (must all pass before visual review):** `npx hyperframes lint` exit 0; `ffprobe` asserts `1920x1080`, `16:9` DAR, ~`30` fps, duration within target bounds (e.g., `180s–420s` for summary), non-empty audio stream with non-silent mean volume (`> -50 dB`), integrated loudness within `-16 LUFS ± 1.5 LU`, and valid non-empty `captions.srt` & `captions.vtt`.
   - **Multimodal contact-sheet visual rubric:** Inspect the generated keyframe contact-sheet PNG for text clipping/overflow, overlapping elements, contrast/legibility at 1080p, visual hierarchy/alignment, terminal/UI readability, and narrative progression across slides. Bounded to 3 fix-and-rerender iterations before stopping with a concrete defect report.

### 3.3 Render Helper Scripts (`.lotan/skills/lotan-video-render/scripts/`)

Both scripts live inside `.lotan/skills/lotan-video-render/scripts/` (so `materializeOwned` includes them automatically during isolated `lotan-video-render` eval runs), are invoked explicitly (`python3 <script>` or `uv run <script>`) relative to the loaded skill directory (or `.lotan/skills/lotan-video-render/scripts/` in checkouts), never rely on file execute bits (`archive.EntryMode = 0o644`), contain zero hardcoded secrets, and support clean deterministic CLI flags:

1. **`tts_synthesize.py`:**
   - Interface: `uv run <skill-dir>/scripts/tts_synthesize.py --manifest <deck.json> --out-dir <audio-dir> [--engine auto|kokoro|piper|elevenlabs] [--voice <id>] [--captions-dir <dir>] [--dry-run]` (also runnable via `python3` in `--dry-run` / test mode using stdlib only).
   - **Engine routing:**
     - `auto` (default): uses Kokoro ONNX (`kokoro-onnx` via PEP 723 `uv` inline metadata / local model cache), falling back to Piper ONNX (`piper`) if Kokoro is unavailable, and failing fast with actionable install hints if neither local neural engine is available.
     - `kokoro` / `piper`: runs only the named local engine; fails fast if absent.
     - `elevenlabs`: requires non-empty `ELEVENLABS_API_KEY` from environment; if missing or HTTP request fails, exits non-zero with Vault/env guidance and **never** silently downgrades to local TTS.
   - **Outputs:** Per-slide normalized WAV files, `audio-manifest.json` containing measured `duration_s` and start/end offsets (adding configured `padding_s`), updated `deck.json` timings (optional `--sync-manifest`), and synchronized `captions.srt` + `captions.vtt` derived from slide cue timings.
2. **`video_qa.py`:**
   - Interface: `python3 <skill-dir>/scripts/video_qa.py --input <raw.mp4> --manifest <deck.json> [--normalize-out <final.mp4>] [--contact-sheet <qa.png>] [--captions-dir <dir>] [--min-duration-s <N>] [--max-duration-s <N>] [--json]` (stdlib Python 3 only; shells out to `ffmpeg` and `ffprobe`).
   - **Behavior:**
     - Preflight verifies `ffmpeg` and `ffprobe` on `PATH` (exit 2 with install hint if missing).
     - When `--normalize-out` is set, runs FFmpeg two-pass `loudnorm` (`I=-16:TP=-1.5:LRA=11`) preserving H.264/AAC MP4 with `+faststart`.
     - Probes output via `ffprobe -v error -print_format json -show_format -show_streams` and FFmpeg `volumedetect`, enforcing exact invariants: `width == 1920`, `height == 1080`, `16:9` aspect ratio, `fps` within `[29.5, 30.5]`, `min_duration_s <= duration <= max_duration_s`, audio stream present and `mean_volume > -50.0 dB`, and non-empty `captions.srt` + `captions.vtt` when `--captions-dir` is given.
     - When `--contact-sheet` is set, extracts one midpoint PNG frame per slide (from `deck.json` cue timestamps) and tiles them via FFmpeg `tile` + `drawtext`/labels into a single contact-sheet PNG for multimodal visual QA.
     - Emits structured JSON report (`passed`, `checks[]`, `metrics`, `contact_sheet`) and exits `0` iff all hard invariants pass, `1` on invariant failure, `2` on missing tools/usage error.

## 4. Behavioral Skill Test Suite & `lotan-t51w` Sequencing

### 4.1 What Exists on `origin/main` vs. In-Flight `epic/lotan-t51w`

| Capability | Status on `origin/main` (`84bac15`) | Status on `epic/lotan-t51w` |
|---|---|---|
| `lotan skill lint\|standards\|audit\|test` | Implemented | Adds `--require-evals` completeness gate + `.agents/skill-standards.toml` |
| `evals/evals.json` schema (`schema_version: 1`) + `tests/test_*.py` runner | Implemented (`internal/skillstd/evals.go`, `internal/skilltest/`) | Unchanged schema; adds completeness assertions |
| `lotan skill eval prepare\|run\|score` | Implemented (single-skill `--skill`, `--catalog`, `--approve-model-run`) | Adds corpus `--all`, `--filter`, `--affected`, `--parallel`, `--max-cost-usd`, fixture `bin/` `PATH` prepending |
| `payload.tar.gz` exclusion of `evals/` and `tests/` | Not yet excluded (`archive.Collect` walks `.lotan/skills/`) | Adds `archive.IsSkillTestPath` exclusion |

### 4.2 Sequencing-Safe Suite Layout (Works Before & After `lotan-t51w` Merges)

Each of the 4 skills ships with full `lotan-t51w`-compliant suites from day one:
- **`lotan-video` (advertised router):**
  - `evals/evals.json`: `trigger` cases (repo summary request, action tutorial request), `anti-trigger` cases (prose doc edit, code refactor, live screenshot capture), and `loaded` delegation cases explicitly asserting delegation to `lotan-video-summary`, `lotan-video-tutorial`, and `lotan-video-render` (satisfying `lotan-t51w` router-delegation rules).
  - `evals/graders/*.py` + `tests/test_video_router.py`: offline positive/negative discrimination tests for router graders.
- **`lotan-video-summary` (hidden):** `evals/evals.json` (`loaded` cases only, zero `trigger` cases): positive summary deck authoring from fixture repo, guardrail refusing fabricated CLI outputs, duration/slide-density guardrails; fixture repo + code graders + `tests/test_summary_graders.py`.
- **`lotan-video-tutorial` (hidden):** `evals/evals.json` (`loaded` cases only, zero `trigger` cases): positive step-by-step tutorial for a declared action, stop-condition when target action is ambiguous/unprovided, checkpoint + expected-output verification; code graders + `tests/test_tutorial_graders.py`.
- **`lotan-video-render` (hidden):** `evals/evals.json` (`loaded` cases only, zero `trigger` cases): full render pipeline with fixture `bin/{ffmpeg,ffprobe,npx,uv}` shims (never `bin/pi`, prepended to trial `PATH` by `evalcore.PiRunner`) logging to `.shim-calls.jsonl`, fail-fast missing `ffmpeg` preflight, fail-loud explicit ElevenLabs without key, and visual QA contact-sheet defect iteration cap; code graders + `tests/test_render_graders.py` (including direct behavioral contract tests for `.lotan/skills/lotan-video-render/scripts/tts_synthesize.py` and `video_qa.py`).
- **Payload hygiene before `lotan-t51w` merges:** All fixture/grader/test files are tiny plain text (< 100 KB total, zero symlinks, zero binaries), so `archive.Collect` stays well within payload caps if merged ahead of `lotan-t51w` and automatically excludes `evals/`/`tests/` once `lotan-t51w` merges.
- **Model-invoking verification (`lotan skill eval`):** If `lotan-t51w` corpus flags are present, run `go run ./cmd/lotan skill eval prepare --filter 'lotan-video*'`, `run --approve-model-run --parallel 4 --max-cost-usd 10`, and `score --json` (`passed: true`, `invalid: 0`, `missing: 0`). Otherwise run the equivalent single-skill `go run ./cmd/lotan skill eval prepare --skill .lotan/skills/<name>.md` (passing `--catalog` with advertised siblings for `lotan-video`) + `run --approve-model-run` + `score --json` across all 4 skills (checking `verdict: "keep"`, `invalid: 0`, `missing: 0`, and all `results[].pass == true`).

## 5. Reproducible Lotan 3–7m Overview Deliverable & Git LFS Hygiene

- **Git LFS & ignore rules:**
  - `.gitattributes`: `docs/videos/**/*.mp4 filter=lfs diff=lfs merge=lfs -text`
  - `.gitignore`: append four separate lines (`docs/videos/**/node_modules/`, `docs/videos/**/audio/`, `docs/videos/**/frames/`, `docs/videos/**/tmp/`) so only reproducible source files and the Git LFS-tracked final MP4 are committed.
  - `docs/README.md`: link `./videos/lotan-overview/README.md` so `mise run go:context:lint` (`docs-index-health`) stays warning-free.
- **Deliverable layout (`docs/videos/lotan-overview/`):**
  - `README.md` (prerequisites and exact commands to re-synthesize narration, re-render HyperFrames MP4, and re-run `video_qa.py`).
  - `deck.json`, `index.html`, `styles.css`, `slides/*.js` (HyperFrames + GSAP dark-mode 16:9 1080p 30fps composition).
  - `captions.srt`, `captions.vtt` (synchronized captions matching measured TTS timings).
  - `lotan-overview.mp4` (final `-16 LUFS` mastered 3–7 minute MP4, Git LFS-tracked).
- **Required content coverage (all grounded in real repository code & CLI output):**
  1. How you interact with and use Lotan (`lotan up`, `lotan drain add`, `lotan status`, `/research` & `/build` workflows).
  2. Animated sample demo (simulated terminal + Hub UI walkthrough showing real `lotan` commands and live state transitions).
  3. Dispatch scheduler, epic/single-bead drains, and isolated Git worktrees.
  4. Multi-harness (`pi`, `claude`, `codex`, `agy`, `generic`) and multi-multiplexer (`herdr-core`, `herdr`, `zellij`, `tmux`, `headless`) architecture.
  5. SDLC workflows and 4-tier personas (`frontier`, `capable`, `balanced`, `efficient` with mechanical floor guards).
  6. Hub UI (`lotan-server` embedded React dashboard) and bead/research dispatch.
  7. Subscription usage throttling, API spend budgets, and OS sandbox confinement.
  8. Managed supervisor and extensible supervisor plugins (`alerts`, `closeout`, `deploy`, `host-hygiene`, `renovate`, `self-release`, `unblock`, `vault`).
  9. Skill/persona/context behavioral evals (`lotan {skill,persona,context} test|eval`) and `lotan bench` agentic benchmark suite.

## 6. Failure Modes & Rollback

| Failure Mode | Mitigation |
|---|---|
| `video-producer` downgraded to `balanced`/`efficient` via `.agents/tiers.toml`, `~/.lotan/tiers.toml`, escape hatch, or `agy-tiers.toml` | Mechanical refusal in `adapters.ValidatePersonaFloors` across adapter render, persona lint, and profile activation, naming persona, tier/provider/family, and minimum tier `capable`. |
| `google-ai-ultra` false positive because `capable` and `balanced` share `gemini-4-neon` | Floor check compares `(Model, Effort)` pairs (`high` vs `medium`), not model ID alone. |
| Host missing `ffmpeg`/`ffprobe` or local TTS runtime | Fail-fast preflight before any render work with actionable OS install commands and Dockerfile recipe in `toolchain-and-docker.md`. |
| User requests `--engine elevenlabs` without `ELEVENLABS_API_KEY` | `tts_synthesize.py` fails loud (non-zero exit + Vault hint) and never silently falls back to local TTS. |
| Rendered slides suffer text clipping, overlap, or low contrast | `video_qa.py` generates a per-slide midpoint contact-sheet PNG; `video-producer` inspects it multimodally and iterates (up to 3 times) until visual rubric passes. |
| Large transient artifacts or raw MP4 committed as normal Git blob | `.gitignore` blocks `node_modules/`, `audio/`, `frames/`, `tmp/`; `.gitattributes` enforces LFS filter on `docs/videos/**/*.mp4`, verified via `git lfs ls-files`. |

**Rollback:** Purely additive persona, skill suite, floor guard, and `docs/videos/lotan-overview/` deliverable with no schema or lifecycle formula changes. Reverting the epic cleanly restores prior state with zero migration.

## 7. Testing Strategy (Aligned with `docs/testing.md`)

All new tests protect observable behavioral contracts; zero tests assert Markdown prose, file existence, or static config inventories.

- **Go behavioral tests:**
  - `internal/tiers/agy_test.go`: `Ladder.AgyTier` returns merged tier bindings per family and `false` for unknown tiers/families.
  - `internal/adapters/persona_floor_test.go`: `ValidatePersonaFloors` & `Render`/`RenderWithOverride` accept `video-producer` at `capable` (including `google-ai-ultra` shared-model `high` vs `medium` effort) and `frontier`, ignore ladders without `video-producer`, and refuse `balanced`, `efficient`, effort downgrade onto `balanced`, per-provider escape-hatch downgrade (including lower-tier model with any effort), and Agy family downgrade.
  - `internal/personalint/lint_test.go`: `Lint` emits `"persona-tier-floor"` error when `video-producer` is downgraded below `capable`.
  - `internal/activation/activate_test.go`: `Render` refuses activated settings when `video-producer` resolves below `capable`.
  - `internal/evalcore/evalcore_test.go`: fixture `bin/` prepended to trial `PATH` only (preserving host `PATH` for graders) and `bin/pi` refused.
- **Offline Python contract tests (`tests/test_*.py` run by `lotan skill test`):**
  - Behavioral tests for `tts_synthesize.py` (engine selection, SRT/VTT timing output, fail-loud ElevenLabs without key) and `video_qa.py` (mock `ffmpeg`/`ffprobe` shims verifying resolution/aspect/fps/duration/silence/loudness failure detection and contact-sheet invocation), plus positive/negative discrimination tests for every code grader.
- **Native static & corpus validators:**
  - `mise run go:generate && mise run go:adapters:check && mise run go:personas:lint && mise run go:skills:lint && mise run go:standards:check && mise run go:context:lint && mise run repo:lint && mise run go:test && mise run go:lint`.
- **Model-invoking skill evals & acceptance media checks:**
  - Standing `lotan skill eval` across all 4 `lotan-video*` skills (suite `passed: true` / single-skill `verdict: "keep"` + all `results[].pass == true`, `0` invalid, `0` missing).
  - Acceptance verification on `docs/videos/lotan-overview/lotan-overview.mp4`: `video_qa.py` exit `0` (`1920x1080`, `16:9`, `30fps`, `180s–420s`, `-16 LUFS`, non-silent audio, valid SRT/VTT; run in the Docker render container if `ffmpeg`/`ffprobe` are not installed on the host), multimodal visual review of the generated contact sheet, and `git lfs ls-files` confirming LFS tracking.
