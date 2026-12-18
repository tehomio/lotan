# Toolchain and Docker

Host preflight, install hints, and an optional hermetic container for
rendering. Run the preflight before any render work and stop on the first
failure with the matching hint; never bundle binaries or voice models into the
repository.

## Preflight

| Check | Command | Needed for |
|---|---|---|
| FFmpeg | `ffmpeg -version` | mastering, loudness, contact sheet |
| ffprobe | `ffprobe -version` | `video_qa.py` invariants |
| Node | `node -v` (22 or newer) | HyperFrames |
| npx | `npx --version` | `npx hyperframes lint` / `render` |
| uv | `uv --version` | `uv run` for TTS dependencies |
| Chromium | see below | HyperFrames rendering |
| git-lfs | `git lfs version` | committing the final MP4 |

Report every missing tool in one message, with its install command. Both
helper scripts also check their own tools (`ffmpeg`/`ffprobe` via
`shutil.which`) and exit 2 with a hint; that is a backstop, not the preflight.

### Chromium

Reuse a Playwright cache when one exists: look for
`${PLAYWRIGHT_BROWSERS_PATH:-$HOME/.cache/ms-playwright}/chromium-*`. Otherwise
install it once with `npx playwright install chromium`. Do not download a
browser inside a skill run unless the requester approved the network use.

## Install hints

| Tool | Ubuntu / Debian | macOS |
|---|---|---|
| ffmpeg, ffprobe | `sudo apt install ffmpeg` | `brew install ffmpeg` |
| node, npx | `sudo apt install nodejs npm` or `nvm install --lts` | `brew install node` |
| uv | `curl -LsSf https://astral.sh/uv/install.sh \| sh` | `brew install uv` |
| git-lfs | `sudo apt install git-lfs && git lfs install` | `brew install git-lfs && git lfs install` |
| piper (optional) | `uv tool install piper-tts` | `uv tool install piper-tts` |

## Voice engines

`tts_synthesize.py --engine auto` tries Kokoro ONNX, then Piper:

```bash
# Kokoro: dependencies on demand, model files from the Kokoro ONNX releases
uv run --with kokoro-onnx --with soundfile python3 scripts/tts_synthesize.py \
  --manifest deck.json --out-dir audio --sync-manifest \
  --kokoro-model ~/.cache/kokoro-onnx/kokoro-v1.0.onnx \
  --kokoro-voices ~/.cache/kokoro-onnx/voices-v1.0.bin

# Piper: binary on PATH plus a .onnx voice (with its .onnx.json next to it)
PIPER_MODEL=~/.cache/piper/en_US-lessac-medium.onnx \
  python3 scripts/tts_synthesize.py --manifest deck.json --out-dir audio --engine piper
```

Model files are downloaded by the operator, outside the repository.
`--dry-run` needs no engine and writes no audio: use it to check the script and
caption timing only.

### ElevenLabs (opt-in)

Only with an explicit `--engine elevenlabs`. The key comes from the
environment; fetch it from Vault without echoing it:

```bash
export ELEVENLABS_API_KEY="$(vault kv get -field=api_key <mount>/elevenlabs)"
```

Never print, log, commit, or pass the key on a command line. A missing key or
failed request is an error (exit 2 or 1); the script never falls back to a
local engine, and neither should you.

## Optional Docker recipe

For headless or CI rendering when the host lacks FFmpeg or a browser. Build once
and mount the repository:

```dockerfile
FROM node:24-bookworm
RUN apt-get update \
 && apt-get install -y --no-install-recommends ffmpeg python3 python3-pip fonts-inter git-lfs \
 && rm -rf /var/lib/apt/lists/*
RUN pip install --no-cache-dir --break-system-packages uv \
 && npm install --global hyperframes \
 && npx --yes playwright install --with-deps chromium
WORKDIR /work
```

```bash
docker build -t lotan-video-render .
docker run --rm -v "$PWD":/work -w /work lotan-video-render \
  python3 .lotan/skills/lotan-video-render/scripts/video_qa.py \
    --input docs/videos/<slug>/<slug>.mp4 --manifest docs/videos/<slug>/deck.json \
    --captions-dir docs/videos/<slug> --json
```

`hyperframes` is installed globally in the image so `npx hyperframes` resolves
offline; on a host where it is not pre-installed, `npx hyperframes` needs
network access on first use.

The container needs network access at build time only. Keep `node_modules/`,
`audio/`, `frames/`, and `tmp/` out of git (they are ignored under
`docs/videos/`).
