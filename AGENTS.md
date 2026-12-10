# Agents

`cohere-transcribe-mcp` is an HTTP MCP server that POSTs audio to an already-running Cohere Transcribe vLLM endpoint (`COHERE_BASE_URL`). It does **not** load model weights.

Default model is **Cohere Transcribe 2.0 Nano** (`cohere-nano`). Use `./scripts/ctm up full` for Transcribe 2.0 (`cohere`).

## Setup (clone → running)

1. Need Docker with GPU access for `asr`; `ffmpeg`/`ffprobe` ship in the MCP image.
2. From the repo root: `./scripts/ctm up` (or `up full`).
3. Compose waits until ASR `/health` is healthy before starting MCP (warm cache: tens of seconds to a couple minutes; first weight download longer). Do not call `transcribe` until `curl -fsS http://127.0.0.1:8084/healthz` succeeds.
4. `curl -fsS http://127.0.0.1:8084/healthz`
5. Point Hermes at **`http://127.0.0.1:8084/mcp`**.
6. Call `transcribe` with an `audio_url` from rss-reader (or a local path). Hermes summarizes — this MCP only returns transcript text + duration.
7. Call `captions` only when SRT or WebVTT is needed. It returns caption text and reuses cached word timestamps for 30 days.

## Module map

- `cmd/cohere-transcribe-mcp` — process entrypoint
- `internal/config` — env loading (`COHERE_*`, `MCP_*`)
- `internal/server` — `/healthz` + streamable HTTP MCP at `/mcp` (`transcribe`, `captions`)
- `internal/captions` — word grouping plus SRT and WebVTT text
- `internal/source` — path jail + URL download (redirects)
- `internal/cohere` — multipart client for `/v1/audio/transcriptions`
- `internal/media` — `ffprobe` / `ffmpeg` split over size/duration caps
- `internal/transcribe` — orchestration + `MCP_MAX_IN_FLIGHT` semaphore + cache `Store` port
- `internal/cache` — SQLite transcript cache adapter (WAL, TTL), plus word-timestamp JSON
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
| `MCP_CACHE_TTL_DAYS` | `30` | Evict rows older than N days; `0` = no expiry |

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
