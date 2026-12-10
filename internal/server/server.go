// Package server exposes /healthz and streamable HTTP MCP.
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/cache"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/config"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/transcribe"
)

// Server is the HTTP front door.
type Server struct {
	cfg        config.Config
	log        *slog.Logger
	mux        *http.ServeMux
	started    time.Time
	svc        *transcribe.Service
	cacheReady bool
}

type transcribeArgs struct {
	Source         string `json:"source" jsonschema:"local file path or audio URL (redirects followed)"`
	Model          string `json:"model,omitempty" jsonschema:"upstream model id (default cohere-nano)"`
	Language       string `json:"language,omitempty" jsonschema:"optional ISO language code or auto"`
	TranscriptMode string `json:"transcript_mode,omitempty" jsonschema:"verbatim (default) or clean"`
}

// New builds an HTTP server with /healthz and /mcp.
func New(cfg config.Config, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	var store transcribe.Store
	if cfg.CacheEnabled {
		db, err := cache.Open(cfg.CacheDB, cfg.CacheTTL())
		if err != nil {
			log.Error("cache open failed; continuing without cache", "path", cfg.CacheDB, "err", err)
		} else {
			store = db
		}
	}
	s := &Server{
		cfg:        cfg,
		log:        log,
		mux:        http.NewServeMux(),
		started:    time.Now().UTC(),
		svc:        transcribe.New(cfg, log, store),
		cacheReady: store != nil,
	}
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)

	mcpServer := mcp.NewServer(&mcp.Implementation{
		Name:    "cohere-transcribe-mcp",
		Version: "0.1.0",
	}, nil)
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "transcribe",
		Description: "Transcribe audio from a local path or URL via Cohere Transcribe. Returns raw transcript text plus duration. Does not summarize.",
	}, s.handleTranscribe)
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "captions",
		Description: "Build SRT and WebVTT captions from word timestamps. Reuses cached timestamps when present. Does not change transcribe.",
	}, s.handleCaptions)

	handler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return mcpServer
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	s.mux.Handle("/mcp", handler)
	s.mux.Handle("/mcp/", handler)
	return s
}

func (s *Server) handleCaptions(ctx context.Context, _ *mcp.CallToolRequest, args transcribeArgs) (*mcp.CallToolResult, any, error) {
	out, err := s.svc.Captions(ctx, transcribe.Request{
		Source:         args.Source,
		Model:          args.Model,
		Language:       args.Language,
		TranscriptMode: args.TranscriptMode,
	})
	if err != nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
			IsError: true,
		}, nil, nil
	}
	payload, _ := json.MarshalIndent(out, "", "  ")
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(payload)}},
	}, out, nil
}

func (s *Server) handleTranscribe(ctx context.Context, _ *mcp.CallToolRequest, args transcribeArgs) (*mcp.CallToolResult, any, error) {
	out, err := s.svc.Run(ctx, transcribe.Request{
		Source:         args.Source,
		Model:          args.Model,
		Language:       args.Language,
		TranscriptMode: args.TranscriptMode,
	})
	if err != nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
			IsError: true,
		}, nil, nil
	}
	payload, _ := json.MarshalIndent(out, "", "  ")
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(payload)}},
	}, out, nil
}

// Handler returns the root HTTP handler.
func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":       true,
		"service":  "cohere-transcribe-mcp",
		"model":    s.cfg.Model,
		"mcp":      "/mcp",
		"uptime_s": int(time.Since(s.started).Seconds()),
	})
}

// ListenAndServe starts the HTTP listener on cfg.Listen.
func (s *Server) ListenAndServe() error {
	s.log.Info("listening",
		"addr", s.cfg.Listen,
		"cohere_base_url", s.cfg.BaseURL,
		"model", s.cfg.Model,
		"mcp", fmt.Sprintf("http://%s/mcp", trimListen(s.cfg.Listen)),
		"cache_enabled", s.cacheReady,
		"cache_db", s.cfg.CacheDB,
		"cache_ttl_days", s.cfg.CacheTTLDays,
	)
	srv := &http.Server{
		Addr:              s.cfg.Listen,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	return srv.ListenAndServe()
}

func trimListen(addr string) string {
	if len(addr) > 0 && addr[0] == ':' {
		return "127.0.0.1" + addr
	}
	return addr
}
