// Package server exposes the HTTP MCP listener and health endpoint.
package server

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/config"
)

// Server is the HTTP front door for health checks and (later) MCP.
type Server struct {
	cfg     config.Config
	log     *slog.Logger
	mux     *http.ServeMux
	started time.Time
}

// New builds an HTTP server with /healthz registered.
func New(cfg config.Config, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{cfg: cfg, log: log, mux: http.NewServeMux(), started: time.Now().UTC()}
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	return s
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
		"uptime_s": int(time.Since(s.started).Seconds()),
	})
}

// ListenAndServe starts the HTTP listener on cfg.Listen.
func (s *Server) ListenAndServe() error {
	s.log.Info("listening", "addr", s.cfg.Listen, "cohere_base_url", s.cfg.BaseURL, "model", s.cfg.Model)
	srv := &http.Server{
		Addr:              s.cfg.Listen,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	return srv.ListenAndServe()
}
