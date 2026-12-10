# cohere-transcribe-mcp

HTTP [MCP](https://modelcontextprotocol.io/) server that turns audio (local path or URL) into text via [Cohere Transcribe 2.0 Nano](https://huggingface.co/CohereLabs/cohere-transcribe-2.0-nano) (default) or Transcribe 2.0, served by vLLM.

This repo is the **client + Compose stack**. Model weights stay in a Hugging Face cache volume — they are not baked into the MCP image.

```text
Hermes  --HTTP-->  mcp(:8084)  --multipart-->  asr(:8011 / vLLM)
```

## Quick start

```bash
docker compose up --build
curl -fsS http://127.0.0.1:8084/healthz
```

Point your MCP client at `http://127.0.0.1:8084`. The `transcribe` tool lands in the next iteration; `/healthz` is live now.

See [AGENTS.md](AGENTS.md) for env knobs, verification commands, and agent setup.

## License

MIT — see [LICENSE](LICENSE).
