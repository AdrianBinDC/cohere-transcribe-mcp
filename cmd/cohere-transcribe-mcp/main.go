// Command cohere-transcribe-mcp is the HTTP MCP entrypoint.
package main

import (
	"log/slog"
	"os"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/config"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/logging"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/server"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := config.Load()
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}
	log = logging.New(cfg.LogLevel, cfg.LogFormat)
	srv := server.New(cfg, log)
	if err := srv.ListenAndServe(); err != nil {
		log.Error("serve", "err", err)
		os.Exit(1)
	}
}
