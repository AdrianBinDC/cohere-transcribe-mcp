# Agents

`cohere-transcribe-mcp` is an HTTP MCP server (Go) that fronts an already-running Cohere Transcribe vLLM endpoint (`COHERE_BASE_URL`) and, for `digest` calls and `clip` queries, a local OpenAI-compatible chat-completions endpoint (`MCP_SUMMARIZER_BASE_URL`). It does **not** load or bundle model weights.

Default ASR profile is **Cohere Transcribe 2.0 Nano** (`cohere-nano`). Use `./scripts/ctm up full` for **Transcribe 2.0** (`cohere`).

---

## Setup (clone → running)

1. Prerequisite: Docker with GPU access for `asr`; `ffmpeg` and `ffprobe` ship inside the MCP image.
2. From the repo root, start the stack: `./scripts/ctm up` (or `./scripts/ctm up full`).
3. Compose waits until `asr` `/health` is healthy before starting `mcp` (warm HF cache: tens of seconds to a couple minutes; first weight download longer). Do not call MCP tools until `/healthz` passes.
4. Verify readiness: `curl -fsS http://127.0.0.1:8084/healthz`
5. Point your MCP client (e.g. Hermes) at **`http://127.0.0.1:8084/mcp`**.

By default the MCP HTTP port is **loopback-only** (MCP streamable HTTP spec). Compose publishes `127.0.0.1:8084` on the host while the container keeps `MCP_LISTEN=:8084`. Running the binary on the host defaults to `MCP_LISTEN=127.0.0.1:8084`.

**Opt-in for trusted LANs (not recommended for untrusted networks):**

- Bare metal / `go run`: `MCP_LISTEN=0.0.0.0:8084` (or `:8084`) before start.
- Compose: change `mcp.ports` to `"8084:8084"` so Docker publishes on all host interfaces.

---

## Tool contracts

| Tool | Purpose | ASR request | Summarizer LLM | Cache behavior |
|---|---|---|---|---|
| `transcribe` | Raw transcript text + duration | Standard `/v1/audio/transcriptions` | **Never** | Reads/writes `transcripts` (30d) |
| `captions` | SRT and WebVTT text | `verbose_json` + word timestamps | **Never** | Reads/writes `word_timestamps` (30d) |
| `digest` | Full summary, abbreviated summary, short-lived MP3 | Reuses `transcripts` & `word_timestamps`; `verbose_json` on miss | **Only when `digest` is called and missing from cache** (thinking off) | Reads/writes `digests` (30d) + MP3 file (30m) |
| `clip` | One speech clip as a short-lived MP3 | Reuses `word_timestamps`; `verbose_json` on a query miss | **Only for `query` clips** (choose, then verify; thinking off) | Reads/writes `clips` (30d) + `audio_metadata` (30d) + MP3 file (30m) |
| `lookup` | Search processed episodes by name, source, or hash | **Never** | **Never** | Reads `audio_metadata` + cache status across tables |

Keep these invariants intact when changing code:

- `transcribe` must stay text + duration only — never summarize and never request timestamps.
- `captions` runs only when captions are requested and shares `word_timestamps` with `digest`.
- `digest` calls the summarizer with thinking disabled (`chat_template_kwargs: {"enable_thinking": false}` by default, adapting to `reasoning_effort: "low"` — never both together — if the upstream rejects or ignores `enable_thinking`, or omitting both if both are rejected) and must never hardcode show names, episode text, or sponsor names.
- `clip` logs each decision (`clip decision`) for path choice, cache hits, anchor, model selection, verification, silence snap, and audio rebuild. Explicit timestamp clips do not call the local model. Query clips choose the smallest matching sentence range, then check that range against neighboring sentences and tighten the boundaries before the final cut.

---

## Cache lifetimes and storage boundaries

All cache keys hash the resolved audio file's SHA-256 plus every setting that changes output (`model`, `language`, `transcript_mode`, and `summarizer_model` for digests).

- **30-day SQLite JSON cache** (`MCP_CACHE_DB`, WAL mode, `MCP_CACHE_TTL_DAYS=30`):
  - `transcripts` — transcript text + duration/metadata
  - `word_timestamps` — word-level timing JSON
  - `digests` — `full_summary`, `abbreviated_summary`, `keep_ranges_json`
  - `clips` — `start_seconds`, `end_seconds`, `clip_text`, `reason`, `verified`, `content_hash`
  - `audio_metadata` — `content_hash`, `source_url`, `source_path`, container tags, resolved podcast/episode names and ASCII slugs (`updated_at` sliding 30d TTL)
  - **Never store raw audio bytes in SQLite.**
- **30-minute short-lived MP3 cache** (`MCP_DIGEST_AUDIO_DIR`, `MCP_DIGEST_AUDIO_TTL_MINUTES=30`):
  - Returned as a file path (`audio_path`), never base64.
  - Expired MP3s are deleted on demand and by a periodic 1-minute background sweeper.
  - **Audio-only rebuild rule:** if an MP3 expires while `keep_ranges` are still cached (< 30 days), rebuild **only** the MP3 from the cached keep ranges — do not re-transcribe, re-time, or re-summarize.
  - Clip MP3s are written under `MCP_DIGEST_AUDIO_DIR/<podcast>/<episode>/` with a filename of podcast, episode, and a short clip slug. The caller copies `audio_path` if the clip must be kept past the 30-minute TTL.
  - Docker Compose bind-mounts `MCP_DIGEST_AUDIO_DIR` at the same path on host and container (`./scripts/ctm up` creates it first so UID 1000 owns it).

---

## Module map

```mermaid
flowchart LR
    Server["internal/server<br/>/healthz · /mcp"] --> Transcribe["internal/transcribe<br/>orchestration + semaphore"]
    Transcribe --> Source["internal/source<br/>path jail · URL download"]
    Transcribe --> Cohere["internal/cohere<br/>vLLM ASR client"]
    Transcribe --> Media["internal/media<br/>ffprobe · split · silence · cut"]
    Transcribe --> Captions["internal/captions<br/>SRT & WebVTT"]
    Transcribe --> Digest["internal/digest<br/>keep ranges · 30m MP3 store"]
    Digest --> Summarizer["internal/summarizer<br/>chat-completions client"]
    Digest --> Media
    Server --> Cache["internal/cache<br/>SQLite WAL (30d JSON)"]
    Transcribe -.-> Cache
```

| Path | Responsibility |
|---|---|
| `cmd/cohere-transcribe-mcp` | Process entrypoint (`slog` JSON logger, config load, HTTP server start) |
| `internal/config` | Environment loading and validation (`COHERE_*`, `MCP_*`) |
| `internal/server` | `/healthz` + stateless streamable HTTP MCP at `/mcp` (`transcribe`, `captions`, `digest`, `clip`, `lookup`) with Origin checks, Skills extension (`skills/list` / `skills/get`), + MP3 expiry sweeper |
| `internal/skills` | Embedded Agent Skill (`skill://cohere-transcribe/SKILL.md`) served via Resources + `io.modelcontextprotocol/skills` |
| `internal/logging` | Shared `slog` helpers: level/format constructors, `ShortHash`, request binding, and privacy-safe `ErrKind` classification |
| `internal/source` | Local path confinement (`MCP_AUDIO_ROOT`) + URL download with redirect cap and consistent `User-Agent` |
| `internal/cohere` | Multipart client for `/v1/audio/transcriptions` (plain and `verbose_json` word timestamps) |
| `internal/media` | `ffprobe` probing, `ffmpeg` oversized split, `silencedetect` parsing, silence-edge snapping with word-time fallback, span merge, and MP3 cut/concat |
| `internal/captions` | Word grouping, split-chunk offset joining, SRT/WebVTT formatting, and caption lint |
| `internal/summarizer` | Small OpenAI-compatible `/v1/chat/completions` client (thinking disabled) + `/v1/models` auto-detection |
| `internal/digest` | Digest orchestration, sentence grouping, keep-range resolution, and 30-minute `AudioStore` |
| `internal/clip` | Clip selection, verification, silence snap, and 30-minute MP3 files under `<podcast>/<episode>/` |
| `internal/transcribe` | Pipeline orchestration, `MCP_MAX_IN_FLIGHT` semaphore, `Store`/`MetadataStore` ports, and `Run` / `Captions` / `Digest` / `Clip` / `Lookup` entrypoints |
| `internal/cache` | Pure-Go SQLite adapter (`modernc.org/sqlite`, WAL, TTL purge) implementing transcript, word, digest, clip, and audio metadata stores |
| `scripts/ctm` | Compose launcher (`up [nano\|full]`, `down`, `logs`, `status`, `pull`) |

---

## Environment knobs

### Core & ASR

| Variable | Default | Meaning |
|---|---|---|
| `MCP_LISTEN` | `127.0.0.1:8084` | HTTP listen address (`:8084` / `0.0.0.0:8084` only on trusted networks; Compose sets `:8084` inside the container) |
| `COHERE_BASE_URL` | `http://127.0.0.1:8011` | Upstream vLLM (Compose: `http://asr:8000`) |
| `COHERE_MODEL` | `cohere-nano` | Default ASR model id |
| `MCP_AUDIO_ROOT` | empty | Optional path jail for local files |
| `MCP_ALLOW_PRIVATE_URLS` | `0` (off) | Allow downloading URLs that resolve to loopback, private, link-local, or CGNAT IPs (blocked by default for SSRF protection) |
| `MCP_ALLOWED_ORIGINS` | empty | Extra Origins allowed on `/mcp` (comma-separated absolute `http(s)` origins). Same-origin and requests with no `Origin` are always allowed; anything else gets HTTP 403. |
| `MCP_MAX_IN_FLIGHT` | `8` | Client-side concurrency semaphore |
| `MCP_MAX_DURATION_S` | `3900` | Split threshold (keep under vLLM decode cap) |
| `MCP_MAX_FILE_SIZE_MB` | `700` | Split / reject threshold |
| `MCP_HTTP_TIMEOUT_S` | `600` | Upstream HTTP timeout |
| `MCP_JSON_RESPONSE` | `0` (off) | When `1`/`true`, force `application/json` MCP responses. Default is SSE so long tools can emit `notifications/progress` and cancel when the client disconnects. |
| `MCP_LOG_LEVEL` | `info` | `slog` minimum level: `debug`, `info`, `warn`, or `error` |
| `MCP_LOG_FORMAT` | `json` | Log format: `json` or `text` |

### SQLite cache

| Variable | Default | Meaning |
|---|---|---|
| `MCP_CACHE` | `1` (on) | Enable SQLite cache; set `0`/`false`/`off` to disable |
| `MCP_CACHE_DB` | `~/.local/share/cohere-transcribe-mcp/cache.db` | SQLite path (Compose: `/data/cache.db`) |
| `MCP_CACHE_TTL_DAYS` | `30` | Evict JSON rows older than N days (`0` = no expiry) |

### Digest & summarizer

| Variable | Default | Meaning |
|---|---|---|
| `MCP_SUMMARIZER_BASE_URL` | `http://127.0.0.1:8000` | Local chat-completions base URL (Compose: `http://host.docker.internal:8000`) |
| `MCP_SUMMARIZER_MODEL` | empty | Summarizer model id (auto-detects first `/v1/models` entry if empty) |
| `MCP_SUMMARIZER_API_KEY` | empty | Optional Bearer token for the summarizer endpoint |
| `MCP_DIGEST_AUDIO_DIR` | `/tmp/cohere-transcribe-mcp-digest` | Shared directory for short-lived digest MP3s |
| `MCP_DIGEST_AUDIO_TTL_MINUTES` | `30` | Lifetime of abbreviated MP3 files before deletion |
| `MCP_AUDIO_BITRATE` | `48k` | Speech MP3 bitrate for `digest` and `clip` (`16k`–`320k`; `<=64k` uses 24 kHz mono) |

---

## Model constraints

- No PCM normalization before ASR — vLLM resamples to 16 kHz mono internally.
- Split with `ffmpeg` only when duration or compressed size exceeds caps (not token math).
- No speaker diarization, free-form ASR prompts, or stdio transport (streamable HTTP only).
- Do not bake model weights into the MCP image.
- Run **one** ASR profile at a time on shared GPUs (`nano` vs `full`).

---

## Long-audio caps (keep these matched)

MCP splits when **either** duration or compressed size exceeds its knobs. vLLM enforces decode limits independently — raising only one side will still fail.

| Knob | Default | Role |
|---|---|---|
| `MCP_MAX_DURATION_S` | `3900` | MCP split threshold (keep under ASR duration) |
| `MCP_MAX_FILE_SIZE_MB` | `700` | MCP split / reject threshold |
| `VLLM_MAX_AUDIO_DECODE_DURATION_S` | `4000` | ASR max decoded seconds per request (~66.7 min) |
| `VLLM_MAX_AUDIO_CLIP_FILESIZE_MB` | `700` | ASR max compressed upload |
| `VLLM_MAX_AUDIO_DECODE_BYTES` | `536870912` (512 MiB) | ASR float32 PCM RAM guard |

Rough math: 16 kHz mono float32 ≈ **64 KB/s** of decoded PCM, so 512 MiB ≈ **~2.2 h** of audio even if duration env is higher. Multi-hour single-request calls need **both** a higher duration **and** a higher `VLLM_MAX_AUDIO_DECODE_BYTES` (plus matching MCP thresholds). Prefer keeping co-tenant defaults and letting MCP split + parallelize chunks instead of raising caps casually.

Run `./scripts/ctm status` to print the effective MCP and ASR caps from Compose.

---

## Verification

Tests do **not** need a GPU, live ASR, or live summarizer. Run before committing or opening a PR:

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

GitHub Actions runs the same checks as **separate jobs** (`gofmt`, `vet`, `golangci-lint`, `test`, `shellcheck`, `hadolint`, `actionlint`, `docker`), plus a thin aggregator check named `CI` that turns green when all of them pass (required by branch protection).

---

## Do not publish

- Do not commit audio files, transcripts, or local experiment output.
- Do not put real episode titles, politician names, or partisan show names in commits, PRs, issues, or docs (use generic stand-ins such as *Example Podcast* and *Episode 42*).
- Do not include personal or machine-specific local paths in commits, PRs, issues, or docs.
