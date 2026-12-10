# Agents

`cohere-transcribe-mcp` is an HTTP MCP server that POSTs audio to an already-running Cohere Transcribe vLLM endpoint (`COHERE_BASE_URL`). It does **not** load model weights.

Default model is **Cohere Transcribe 2.0 Nano** (`cohere-nano`). Use `./scripts/ctm up full` for Transcribe 2.0 (`cohere`).

## Setup (clone → running)

1. Need Docker with GPU access for `asr`; `ffmpeg`/`ffprobe` ship in the MCP image.
2. From the repo root: `./scripts/ctm up` (or `up full`).
3. Compose waits until ASR `/health` is healthy before starting MCP (warm cache: tens of seconds to a couple minutes; first weight download longer). Do not call `transcribe` until `curl -fsS http://127.0.0.1:8084/healthz` succeeds.
4. `curl -fsS http://127.0.0.1:8084/healthz`
5. Point Hermes at **`http://127.0.0.1:8084/mcp`**.
6. Call `transcribe` with an `audio_url` from rss-reader (or a local path). Hermes summarizes — `transcribe` only returns transcript text + duration and never summarizes.
7. Call `captions` only when SRT or WebVTT is needed. It returns caption text and reuses cached word timestamps for 30 days.
8. Call `digest` only when you want a full summary, an abbreviated summary, and a short-lived (30-minute) MP3 with ads and filler removed. Summarization runs only when `digest` is called and missing from cache.

## Module map

- `cmd/cohere-transcribe-mcp` — process entrypoint
- `internal/config` — env loading (`COHERE_*`, `MCP_*`)
- `internal/server` — `/healthz` + streamable HTTP MCP at `/mcp` (`transcribe`, `captions`, `digest`)
- `internal/captions` — word grouping plus SRT and WebVTT text
- `internal/digest` — digest orchestration, sentence/keep-range resolution, and 30-minute MP3 store/sweeper
- `internal/summarizer` — OpenAI-compatible `/v1/chat/completions` client (thinking disabled)
- `internal/source` — path jail + URL download (redirects)
- `internal/cohere` — multipart client for `/v1/audio/transcriptions`
- `internal/media` — `ffprobe` / `ffmpeg` split over size/duration caps, silence detection/snapping, and MP3 cutting
- `internal/transcribe` — orchestration + `MCP_MAX_IN_FLIGHT` semaphore + cache `Store` port
- `internal/cache` — SQLite transcript cache adapter (WAL, TTL), word-timestamp JSON, and digest JSON (no raw audio)
- `scripts/ctm` — Compose launcher (`nano` / `full`)

## Env knobs

| Variable | Default | Meaning |
|---|---|---|
| `MCP_LISTEN` | `:8084` | HTTP listen address |
| `COHERE_BASE_URL` | `http://127.0.0.1:8011` | Upstream vLLM (Compose: `http://asr:8000`) |
| `COHERE_MODEL` | `cohere-nano` | Default model id |
| `MCP_AUDIO_ROOT` | empty | Optional path jail for local files |
| `MCP_MAX_IN_FLIGHT` | `8` | Client-side concurrency semaphore |
| `MCP_MAX_DURATION_S` | `3900` | Split threshold (under vLLM ~4000s) |
| `MCP_MAX_FILE_SIZE_MB` | `700` | Split threshold |
| `MCP_HTTP_TIMEOUT_S` | `600` | Upstream HTTP timeout |
| `MCP_CACHE` | `1` (on) | Transcript cache; set `0`/`false`/`off` to disable |
| `MCP_CACHE_DB` | `~/.local/share/cohere-transcribe-mcp/cache.db` | SQLite path (Compose: `/data/cache.db`) |
| `MCP_CACHE_TTL_DAYS` | `30` | Evict JSON cache rows older than N days; `0` = no expiry |
| `MCP_SUMMARIZER_BASE_URL` | `http://127.0.0.1:8000` | Local chat-completions base URL (Compose: `http://host.docker.internal:8000`) |
| `MCP_SUMMARIZER_MODEL` | empty (auto-detect `/v1/models`) | Default summarizer model id |
| `MCP_SUMMARIZER_API_KEY` | empty | Optional Bearer token for the summarizer endpoint |
| `MCP_DIGEST_AUDIO_DIR` | `/tmp/cohere-transcribe-mcp-digest` | Shared directory for short-lived digest MP3s |
| `MCP_DIGEST_AUDIO_TTL_MINUTES` | `30` | Lifetime of abbreviated MP3 files before deletion |

## Digest cache lifetimes and rules

- **30-day JSON cache** (SQLite, keyed by audio content hash + settings; no raw audio bytes stored): transcript text, word timestamps, full summary, abbreviated summary, and keep ranges.
- **30-minute MP3 lifetime**: abbreviated MP3 files live in `MCP_DIGEST_AUDIO_DIR` and are deleted after 30 minutes (both on demand and by a periodic background sweeper).
- **No-repeat-work rule**: summarization runs only when `digest` is requested and missing from cache (`transcribe` never summarizes or requests word timestamps). If a digest MP3 has expired while keep ranges are still cached, only the MP3 is rebuilt from cached keep ranges without re-transcribing, re-timing, or re-summarizing.

## Model constraints

- No PCM normalize by default — vLLM resamples to 16 kHz mono.
- Split with `ffmpeg` only over duration/size caps — not Nemotron token math.
- No diarization, free-form prompts, or stdio transport (HTTP only).
- Do not bake weights into the MCP image.
- Run **one** ASR profile at a time on shared GPUs (`nano` vs `full`).

## Long-audio caps (keep these matched)

MCP splits when **either** duration or compressed size exceeds its knobs. vLLM also enforces decode limits independently — raising only one side will still fail.

| Knob | Default | Role |
|---|---|---|
| `MCP_MAX_DURATION_S` | `3900` | MCP split threshold (keep under ASR duration) |
| `MCP_MAX_FILE_SIZE_MB` | `700` | MCP split / reject threshold |
| `VLLM_MAX_AUDIO_DECODE_DURATION_S` | `4000` | ASR max decoded seconds per request (~66.7 min) |
| `VLLM_MAX_AUDIO_CLIP_FILESIZE_MB` | `700` | ASR max compressed upload |
| `VLLM_MAX_AUDIO_DECODE_BYTES` | `536870912` (512 MiB) | ASR float32 PCM RAM guard |

Rough math: 16 kHz mono float32 ≈ **64 KB/s** of decoded PCM. So 512 MiB ≈ **~2.2 h** of audio even if duration env is higher. Multi-hour single-request needs **both** a higher duration **and** a higher `VLLM_MAX_AUDIO_DECODE_BYTES` (and matching MCP thresholds). Prefer keeping Spark co-tenant defaults and letting MCP split + parallelize chunks instead of raising caps casually.

`./scripts/ctm status` prints the effective MCP/ASR cap env from Compose.

## Verification

Tests do **not** need a GPU or live ASR. Before committing or opening a PR:

```bash
gofmt -l .   # must print nothing
go vet ./...
golangci-lint run
go test ./... -count=1
shellcheck scripts/*
hadolint --config .hadolint.yaml Dockerfile
actionlint
docker build -t cohere-transcribe-mcp:ci .
```

## Do not publish

- Do not commit large audio files or transcripts.
- Do not put episode titles, politician names, or partisan show names in commits, PRs, issues, or docs.
- Do not include personal or machine-specific local paths in commits, PRs, issues, or docs.
