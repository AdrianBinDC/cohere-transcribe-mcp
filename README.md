# cohere-transcribe-mcp

HTTP [MCP](https://modelcontextprotocol.io/) server that turns audio (local path or URL) into text via [Cohere Transcribe 2.0 Nano](https://huggingface.co/CohereLabs/cohere-transcribe-2.0-nano) (default) or [Transcribe 2.0](https://huggingface.co/CohereLabs/cohere-transcribe-2.0), served by vLLM.

This repo is the **client + Compose stack**. Model weights stay in a Hugging Face cache volume — they are not baked into the MCP image.

```text
Hermes  --HTTP-->  mcp(:8084/mcp)  --multipart-->  asr(:8011 / vLLM)
rss-reader supplies audio_url; Hermes summarizes the transcript.
```

## Quick start

```bash
./scripts/ctm up          # Nano (450M) — default
# ./scripts/ctm up full   # Transcribe 2.0 (2B)

curl -fsS http://127.0.0.1:8084/healthz
```

Point your MCP client at **`http://127.0.0.1:8084/mcp`**.

### Tools

`transcribe(source, model?, language?, transcript_mode?)`

- `source`: local path (optional `MCP_AUDIO_ROOT` jail) or URL (redirects followed, e.g. podcast CDNs)
- Returns JSON: `text`, `duration_seconds`, `model`, optional `language` / `chunks` / `cache_hit`
- Persists transcripts in SQLite (on by default, 30-day TTL) so repeat `transcribe` of the same audio skips the GPU
- Does **not** summarize, fetch RSS, or queue jobs
- Does **not** request timestamps or return captions

`captions(source, model?, language?, transcript_mode?)`

- Builds SRT and WebVTT from word timestamps
- Returns JSON: `srt`, `vtt`, `cue_count`, optional `cache_hit`
- Caches word timestamps for the same 30-day TTL, keyed by audio content and transcription settings
- A second captions call for the same audio reuses those timestamps and skips a new timestamp request
- Runs only when captions are requested

`digest(source, model?, language?, transcript_mode?, summarizer_model?)`

- Builds a full summary of the original transcript, an abbreviated summary of the kept material, and a short-lived speech MP3 with ads, sponsor reads, previews, and filler removed
- Calls the configured local chat-completions endpoint (`MCP_SUMMARIZER_BASE_URL`, thinking disabled) only when `digest` is requested and the needed summary or keep ranges are missing from cache; plain `transcribe` never summarizes
- Returns JSON: `full_summary`, `abbreviated_summary`, `audio_path`, `audio_expires_at`, `original_duration_seconds`, `abbreviated_duration_seconds`, `removed_duration_seconds`, `keep_ranges`, `model`, `summarizer_model`, `cache_hits`
- Cache lifetimes:
  - **30 days** (SQLite JSON, no raw audio stored): transcript text, word timestamps, full summary, abbreviated summary, and keep ranges
  - **30 minutes** (short-lived file on disk): abbreviated MP3 at `audio_path`, automatically deleted after expiry
- No-repeat-work rule: a repeat `digest` within 30 minutes reuses cached JSON and the existing MP3 without calling ASR or the summarizer; if the MP3 has expired (> 30 minutes) while keep ranges are still cached (< 30 days), only the MP3 is rebuilt from the cached keep ranges without re-transcribing, re-timing, or re-summarizing

## Ops

| Command | Meaning |
|---|---|
| `./scripts/ctm up [nano\|full]` | Build/start stack |
| `./scripts/ctm down` | Stop |
| `./scripts/ctm logs` | Follow logs |
| `./scripts/ctm status` | Health |

JSON logs include `download_ms`, `upstream_ms`, `total_ms`, and `in_flight` so you can see CDN vs GPU bottlenecks.

Long files over ~65 minutes are split client-side; chunks upload in parallel (`MCP_MAX_IN_FLIGHT`). Keep MCP and vLLM duration/size/**decode-bytes** caps matched — see [AGENTS.md](AGENTS.md).

See [AGENTS.md](AGENTS.md) for env knobs, verification, and agent setup.

## License

MIT — see [LICENSE](LICENSE).
