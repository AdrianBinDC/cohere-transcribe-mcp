# MCP client image only. Does not include model weights or vLLM.
FROM golang:1.27-bookworm AS build
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/cohere-transcribe-mcp ./cmd/cohere-transcribe-mcp

FROM debian:bookworm-slim
RUN apt-get update \
	&& apt-get install -y --no-install-recommends ca-certificates curl ffmpeg \
	&& rm -rf /var/lib/apt/lists/* \
	&& useradd --create-home --uid 1000 mcp \
	&& mkdir -p /data /tmp/cohere-transcribe-mcp-digest \
	&& chown mcp:mcp /data /tmp/cohere-transcribe-mcp-digest
COPY --from=build /out/cohere-transcribe-mcp /usr/local/bin/cohere-transcribe-mcp
USER mcp
EXPOSE 8084
ENV MCP_LISTEN=:8084
ENV MCP_CACHE_DB=/data/cache.db
ENV MCP_DIGEST_AUDIO_DIR=/tmp/cohere-transcribe-mcp-digest
CMD ["cohere-transcribe-mcp"]
