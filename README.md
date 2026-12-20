# 🎙️ cohere-transcribe-mcp

Turn any local audio file or podcast URL into **clean transcripts**, **synced SRT/WebVTT captions**, **condensed, ad-free audio digests with summaries**, or **short speech clips** — all through one lightweight HTTP [MCP](https://modelcontextprotocol.io/) server powered by local [Cohere Transcribe 2.0 Nano](https://huggingface.co/CohereLabs/cohere-transcribe-2.0-nano) (default) or [Cohere Transcribe 2.0](https://huggingface.co/CohereLabs/cohere-transcribe-2.0) on vLLM.

This repo ships the **Go MCP client + Docker Compose stack**. Model weights stay in your Hugging Face cache volume — never baked into the MCP container image.

---

## ✨ Why use it

- 🧰 **Five purpose-built MCP tools** — `transcribe`, `captions`, `digest`, `clip`, and `lookup`. Each does one job well, and you only pay GPU/LLM time for what you actually ask for.
- 📘 **Skills over MCP** — ships an embedded Agent Skill (`skill://cohere-transcribe/SKILL.md`) so hosts that support `io.modelcontextprotocol/skills` can load the intended tool choreography without an external skill file.
- 🎧 **Quote and topic clips** — `clip` finds one spoken passage from an exact quote, an approximate quote, or a topic, then checks the chosen boundaries before cutting the MP3.
- ✂️ **Tight, ad-free listening digests** — `digest` summarizes an episode, picks the high-signal timed segments (dropping ads, sponsor reads, long previews, and filler), snaps cuts to nearby silence with `ffmpeg`, stitches a compact MP3, and writes an abbreviated summary of what survived.
- ⚡ **Zero wasted GPU or LLM work** — transcripts, word timestamps, summaries, and keep ranges are keyed by audio content hash and cached in SQLite for **30 days** across tools. Abbreviated MP3s live on disk for **30 minutes** and rebuild audio-only from cached keep ranges if expired.
- 🎧 **Built for real-world podcasts** — follows CDN redirects automatically (with SSRF blocking), splits multi-hour audio over ~65 minutes on the client side, streams multipart ASR uploads, and transcribes chunks in parallel (`MCP_MAX_IN_FLIGHT`).
- 📡 **Live progress notifications** — `captions` and `clip` emit SSE progress notifications while long audio is processed.
- 🪶 **Low-footprint by default** — boots with **Cohere Transcribe 2.0 Nano (450M)** for shared-GPU co-tenancy, or switches to **Transcribe 2.0 (2B)** with `./scripts/ctm up full`. Output speech MP3s default to `48k` mono (`MCP_AUDIO_BITRATE`, range `16`–`320`).

```mermaid
flowchart LR
    Client["MCP Client<br/>(Hermes / Agent)"] -->|"HTTP POST /mcp"| MCP["cohere-transcribe-mcp<br/>:8084 + ffmpeg"]
    MCP -->|"multipart audio"| ASR["Cohere Transcribe vLLM<br/>:8011 /v1/audio/transcriptions"]
    MCP -.->|"digest and clip query · thinking off"| LLM["Local Summarizer LLM<br/>:8000 /v1/chat/completions"]
    MCP <-->|"30-day JSON cache"| DB[("SQLite WAL<br/>transcripts · words · digests · clips · metadata")]
    MCP -->|"30-min TTL"| MP3["Digest and clip MP3s<br/>MCP_DIGEST_AUDIO_DIR"]
```

---

## 🚀 Quick start

```bash
./scripts/ctm up          # Nano (450M) — default
# ./scripts/ctm up full   # Transcribe 2.0 (2B)

curl -fsS http://127.0.0.1:8084/healthz
```

Point your MCP client at **`http://127.0.0.1:8084/mcp`**.

The default setup binds MCP to **localhost only**: the Go binary listens on `127.0.0.1:8084`, and Compose maps **`127.0.0.1:8084:8084`** on the host (the container still uses `MCP_LISTEN=:8084` internally). To expose MCP on your LAN, explicitly set `MCP_LISTEN=0.0.0.0:8084` for a bare-metal run, or change the Compose port publish to `"8084:8084"`.

On **Linux**, if your local summarizer LLM binds to `127.0.0.1:8000` without an API key, add the optional host-network overlay so `mcp` can reach it directly over loopback (while staying bound to `127.0.0.1:8084`):

```bash
docker compose -f docker-compose.yml -f docker-compose.host.yml up -d
```

If your summarizer requires bearer auth, set `MCP_SUMMARIZER_API_KEY`.

---

## 🛠️ Tools

| Tool | Best for | Uses ASR | Uses local LLM | Output |
|---|---|---|---|---|
| 📝 `transcribe` | Fast raw transcript text | Yes (cached 30d) | Never | Transcript text + duration |
| 💬 `captions` | Subtitles / time-synced text | Word timestamps (cached 30d) | Never | `srt` + `vtt` + cue count |
| ✂️ `digest` | Summaries + shortened ad-free MP3 | Reuses transcript & word caches | Only when missing from cache | Full summary, short summary, 30m MP3 path |
| 🎧 `clip` | One quote, topic, or timestamp range | Reuses word timestamps; fetches them on a query miss | Only for `query` clips, to choose and then verify | Clip text, times, and a 30m MP3 path |
| 🔎 `lookup` | Find previously processed episodes | Never | Never | Stored metadata, source refs, and cache status |

### 1. 📝 `transcribe(source?, content_hash?, model?, language?, transcript_mode?)`

Fast speech-to-text from a local file (optional `MCP_AUDIO_ROOT` jail), URL (follows redirects), or cached `content_hash` (mutually exclusive with `source`).

- **Returns:** `text`, `duration_seconds`, `content_hash`, `model`, plus optional `language`, `chunks`, and `cache_hit`.
- **Lean by contract:** never requests word timestamps, never generates captions, and never calls the summarizer.
- **Cached 30 days:** repeating `transcribe` on identical audio bytes — or passing `content_hash` — skips the GPU and re-download completely.

### 2. 💬 `captions(source?, content_hash?, model?, language?, transcript_mode?)`

Generates ready-to-use **SRT** (`HH:MM:SS,mmm`) and **WebVTT** (`WEBVTT`, `HH:MM:SS.mmm`) captions from word-level timestamps by `source` or cached `content_hash`.

- **Returns:** `srt`, `vtt`, `cue_count`, `content_hash`, and optional `cache_hit`.
- **Smart grouping & offsets:** breaks cues cleanly at sentence boundaries, duration, or line length, and keeps split long-audio chunks aligned to the original timeline.
- **Cached 30 days:** word timestamps are shared with `digest`; repeat calls (or calls by `content_hash`) rebuild captions locally with zero GPU work and zero HTTP downloads.

### 3. ✂️ `digest(source?, content_hash?, model?, language?, transcript_mode?, summarizer_model?)`

Turns a long recording (for example, *Example Podcast — Episode 42*) from `source` or cached `content_hash` into a full summary, a tight ad-free listening cut, and an abbreviated summary of the kept material.

1. Reuses cached transcript and word timestamps when present (or fetches them in one `verbose_json` pass).
2. Asks your local OpenAI-compatible chat-completions server (`MCP_SUMMARIZER_BASE_URL`, thinking disabled) for a **full summary** of the original transcript. If a reasoning model exhausts `max_tokens` and returns truncated/empty content, the client automatically retries with a doubled budget.
3. Selects high-signal timed keep ranges — keeping main claims and key details while dropping ads, sponsor reads, previews, and filler.
4. Snaps cut boundaries to nearby silence with `ffmpeg` (using fast seeking and window-scoped silence detection, falling back gracefully to word edges if no silence is nearby) and joins the kept segments into a single speech MP3 (`MCP_AUDIO_BITRATE`, default `48k` mono).
5. Writes an **abbreviated summary** covering only the kept material.

When called with `content_hash`, warm JSON + fresh MP3 cache hits return immediately with zero HTTP downloads; if the MP3 expired, `digest` re-retrieves the stored source (verifying SHA-256 to guard against dynamic ad insertion) and rebuilds only the MP3.

Example response:

```json
{
  "full_summary": "Overview of Example Podcast Episode 42 and each main topic...",
  "abbreviated_summary": "Concise overview and bullets for the kept claims...",
  "audio_path": "/tmp/cohere-transcribe-mcp-digest/<hash>.mp3",
  "audio_expires_at": "2026-12-10T16:30:00Z",
  "original_duration_seconds": 2418.5,
  "abbreviated_duration_seconds": 612.4,
  "removed_duration_seconds": 1806.1,
  "keep_ranges": [
    { "start": 12.4, "end": 184.2, "reason": "Main claim and supporting data." }
  ],
  "content_hash": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
  "model": "cohere-nano",
  "summarizer_model": "local-model",
  "cache_hits": {
    "transcript": true,
    "words": true,
    "full_summary": false,
    "keep_ranges": false,
    "abbreviated_summary": false,
    "audio": false
  }
}
```

---

### 4. 🎧 `clip(source?, content_hash?, podcast?, episode?, query?, start_seconds?, end_seconds?, max_duration_s?, pad_before_s?, pad_after_s?, snap_to_silence?, model?, language?, transcript_mode?, summarizer_model?)`

Extracts one contiguous speech clip from a recording such as *Example Podcast — Episode 42*. Provide either `source` or a cached `content_hash` from `lookup`, and either `query` or both `start_seconds` and `end_seconds`.

Optional `podcast` and `episode` hints can be passed on `transcribe`, `captions`, `digest`, or `clip` when an audio file lacks container ID3 tags.

**Quote or topic.** Pass `query` with an exact quote, an approximate quote, or a short description of the moment:

```json
{
  "source": "https://example.com/episode-42.mp3",
  "podcast": "Example Podcast",
  "episode": "Episode 42",
  "query": "the two things that never become obsolete"
}
```

For a query, `clip` reuses cached word timestamps, or fetches them once if they are missing. It groups those words into numbered sentences and looks for an exact phrase match. The local model then chooses the smallest sentence range that matches the request. A second pass checks that choice against the candidate and a few neighboring sentences. That check can shrink or expand the start and end so the clip stays on the requested line, and it rejects a candidate that does not match. The accepted boundaries are the ones used for the final cut.

**Explicit times.** Pass `start_seconds` and `end_seconds` to cut a known window. This path does not call the local model and does not start transcription. If word timestamps are already cached, the clip text is filled in from them.

```json
{
  "source": "https://example.com/episode-42.mp3",
  "start_seconds": 66.4,
  "end_seconds": 81.8
}
```

**Re-retrieving by `content_hash`.** Pass `content_hash` from `lookup` or any prior tool result (`transcribe`, `captions`, `digest`, `clip`) to cut another clip from a previously processed episode. On warm clip + fresh MP3 cache hits, no download occurs. On a cache miss or expired MP3, if the stored source is a URL, re-downloading it is normal work and not an error. If the re-downloaded bytes no longer match `content_hash` (for example, dynamic ad insertion), `clip` fails explicitly instead of cutting shifted timestamps. If the stored source is a local file that no longer exists, `clip` returns a missing-file error naming that path.

Optional controls:

- `max_duration_s` is a soft length target for query clips.
- `pad_before_s` and `pad_after_s` keep a little extra audio around the chosen span.
- `snap_to_silence` defaults to `true` and moves cut edges to nearby silence when a pause is close enough. Otherwise the sentence or requested edges stay in place.

The tool returns `clip_text`, the chosen times, and `audio_path`. `MCP_DIGEST_AUDIO_DIR` is the root (keep it dedicated to this cache — the 30-minute sweeper deletes expired `.mp3` files under it). Each clip is stored as `<podcast>/<episode>/<podcast>-<episode>-<short-slug>-<id>.mp3`, using stored metadata or container tags. The MP3 expires after 30 minutes, so copy `audio_path` if you need to keep it. A later identical request reuses the cached boundaries, and rebuilds only the MP3 if that file has expired.

Example response:

```json
{
  "audio_path": "/tmp/cohere-transcribe-mcp-digest/example-podcast/episode-42/example-podcast-episode-42-two-kinds-of-tools-abcdef12.mp3",
  "audio_expires_at": "2026-12-10T18:30:00Z",
  "start_seconds": 1501.12,
  "end_seconds": 1505.84,
  "duration_seconds": 4.75,
  "original_duration_seconds": 2418.5,
  "clip_text": "There are two kinds of tools that stay useful for a long time.",
  "reason": "This sentence states the requested point.",
  "verified": true,
  "content_hash": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
  "model": "cohere-nano",
  "summarizer_model": "local-model",
  "cache_hits": {
    "words": true,
    "clip": false,
    "audio": false
  }
}
```

Decision logs use the message `clip decision` and record path choice, cache hits, phrase match, model selection, the boundary check, silence snapping, retrieval, and audio rebuilds.

### 5. 🔎 `lookup(content_hash?, source?, podcast?, episode?, query?, limit?)`

Searches the 30-day `audio_metadata` table without calling ASR or the local LLM. Returns each matching episode's `content_hash`, stored `source_url` / `source_path`, resolved podcast and episode names/slugs, container tags, and cache status (`has_transcript`, `has_words`, `has_digest`, `clip_count`).

---

## 🧠 Caching & no-repeat-work rules

All cache entries are keyed by **audio content SHA-256 + effective settings** (model, language, transcript mode, and summarizer model for digests). Raw source audio is **never** stored in SQLite.

```mermaid
flowchart TD
    Start["digest(source)"] --> Resolve["Resolve path or URL + SHA-256 hash"]
    Resolve --> CheckJSON{"Digest JSON in SQLite?<br/>(30-day TTL)"}
    CheckJSON -->|"Hit"| CheckMP3{"MP3 fresh on disk?<br/>(30-min TTL)"}
    CheckMP3 -->|"Hit"| Return["Return summaries + audio_path<br/>(0 ASR · 0 LLM · 0 cut)"]
    CheckMP3 -->|"Expired"| Rebuild["Cut & join MP3 from cached keep_ranges<br/>(0 ASR · 0 LLM)"] --> Return
    CheckJSON -->|"Miss"| ASR["Reuse or fetch transcript + word timestamps"]
    ASR --> Full["Full summary (local LLM)"]
    Full --> Keep["Choose keep_ranges + snap to silence"]
    Keep --> Cut["Cut & join short MP3 (30-min TTL)"]
    Cut --> Short["Abbreviated summary of kept text"]
    Short --> Save["Save JSON to SQLite (30-day TTL)"] --> Return
```

| Artifact | Storage | Lifetime | Repeat behavior |
|---|---|---|---|
| Transcript text | SQLite (`transcripts`) | 30 days | Reused by `transcribe` and `digest` |
| Word timestamps | SQLite (`word_timestamps`) | 30 days | Reused by `captions` and `digest` |
| Full summary, short summary, keep ranges | SQLite (`digests`) | 30 days | Reused by `digest`; no repeat LLM calls |
| Abbreviated MP3 | `MCP_DIGEST_AUDIO_DIR` | 30 minutes | Auto-deleted after 30m; if expired while keep ranges are cached, **only the MP3 is rebuilt** |
| Clip boundaries and clip text | SQLite (`clips`) | 30 days | Reused by `clip`; an expired MP3 is rebuilt from the cached start and end |
| Episode metadata and source refs | SQLite (`audio_metadata`) | 30 days (sliding `updated_at`) | Extracted once per audio hash; reused by `lookup` and `clip` folder naming |
| Clip MP3 | `MCP_DIGEST_AUDIO_DIR/<podcast>/<episode>/` | 30 minutes | Same sweeper as digest audio; keep `MCP_DIGEST_AUDIO_DIR` dedicated to this cache and copy `audio_path` if it should be kept |

- **No hidden work:** summarization runs **only** when `digest` is called and its summary or keep ranges are missing from cache. The local model runs for `clip` only when a `query` is requested and that clip is missing from cache. Plain `transcribe` and `captions` never call the summarizer.
- **Host-readable MP3 path:** Docker Compose bind-mounts `MCP_DIGEST_AUDIO_DIR` (default `/tmp/cohere-transcribe-mcp-digest`) at the same path inside and outside the container so callers can open `audio_path` directly.

---

## ⚙️ Operations

| Command | Meaning |
|---|---|
| `./scripts/ctm up [nano\|full]` | Build and start `mcp` + `asr` (default: `nano`) |
| `./scripts/ctm down` | Stop the stack |
| `./scripts/ctm logs` | Follow container logs |
| `./scripts/ctm status` | Container status, `/healthz`, and active MCP/ASR caps |
| `./scripts/ctm pull` | Pull upstream images |

- 📊 **Privacy-preserving structured observability:** configurable via `MCP_LOG_LEVEL` (`debug|info|warn|error`) and `MCP_LOG_FORMAT` (`json|text`). Logs record `download_ms`, `probe_ms`, `upstream_ms`, `total_ms`, stage timings, cache-hit flags, summarizer token usage (`prompt_tokens`, `completion_tokens`, `reasoning_tokens`), and `in_flight` concurrency without logging raw transcripts or secrets.
- 🛡️ **Hardening:** URL downloads block SSRF targets, and `MCP_AUDIO_ROOT` enforces symlink-safe path jailing.
- 🧩 **Long-audio chunking:** Files over ~65 minutes (`MCP_MAX_DURATION_S=3900`) or `MCP_MAX_FILE_SIZE_MB=700` are split client-side and uploaded in parallel. Keep MCP and vLLM duration, file-size, and **decode-bytes** caps matched — see [AGENTS.md](AGENTS.md).

See [AGENTS.md](AGENTS.md) for all environment knobs, module layout, architecture constraints, and local verification commands.

## 📄 License

MIT — see [LICENSE](LICENSE).
