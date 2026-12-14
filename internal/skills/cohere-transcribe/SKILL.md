---
name: cohere-transcribe
description: Use this MCP's tools for podcast/audio transcription, captions, digests, clips, and cache lookup.
---

# Cohere Transcribe MCP

Triggers: transcribe this episode, summarize / digest audio, captions / SRT / VTT,
clip a quote or topic, look up a cached show or episode.

This skill covers **only** the cohere-transcribe MCP tools. Prefer these tools over
guessing show names, inventing sponsor reads, or re-fetching audio when the cache
already has the answer.

## Tool choice

Pick **one** primary tool for the user's ask:

| User wants | Call | Do not also |
|---|---|---|
| Raw transcript text | `transcribe` | `digest` (unless they also want a summary) |
| SRT / WebVTT captions | `captions` | `transcribe` first — captions fetch timestamps themselves |
| Summary + shortened ad-free MP3 | `digest` | `transcribe` — digest already reuses/caches the transcript |
| One quote, topic, or time range as MP3 | `clip` | Full-episode `digest` unless they asked for that too |
| Find a previously processed episode | `lookup` | Re-download audio just to rediscover metadata |

`digest` alone is enough for a full summary, an abbreviated summary, and a short-lived
MP3 path. Only call `transcribe` when the user explicitly wants raw transcript text.

## Sources

- `source` may be a local path (honors optional `MCP_AUDIO_ROOT` jail) or an HTTP(S) URL.
- URLs follow redirects; use the episode's direct audio URL when you have one.
- `transcribe`, `captions`, `digest`, and `clip` all return `content_hash` and accept
  `content_hash` (mutually exclusive with `source`) to reuse cached results without
  re-downloading. Prefer `content_hash` from a prior `lookup` / `digest` / `transcribe` /
  `captions` / `clip` result when the file is already cached instead of re-passing a long URL.
- Optional `podcast` / `episode` labels (for example *Example Podcast*, *Episode 42*) are
  for cache lookup and clip folder naming — never invent political or partisan show titles.

## Cache expectations

- Transcripts, word timestamps, digests, clips, and audio metadata: **30-day** SQLite cache
  keyed by audio SHA-256 plus model/language/mode (and summarizer model for digests).
- Digest and clip MP3 files: **30-minute** disk TTL. If an MP3 expires but keep ranges /
  clip metadata remain, the server rebuilds **audio only** — no re-transcribe or re-summarize.
- Repeat calls on the same audio bytes are cheap; prefer `lookup` before re-processing when
  the user is asking about something already digested.

## Output habits

- Present `abbreviated_summary` by default for digests; offer `full_summary` on request.
- Return caption `srt` / `vtt` text as-is; do not rewrite timings.
- For clips, report `clip_text` and the chosen start/end times with the `audio_path`.
- Do not invent sponsor names, guest lists, or episode titles that the tools did not return.
