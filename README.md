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
