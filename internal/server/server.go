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
	Podcast        string `json:"podcast,omitempty" jsonschema:"optional show or podcast name stored for lookup and clip naming"`
	Episode        string `json:"episode,omitempty" jsonschema:"optional episode title stored for lookup and clip naming"`
}

type clipArgs struct {
	Source          string   `json:"source,omitempty" jsonschema:"local file path or audio URL (redirects followed); omit when content_hash is set"`
	ContentHash     string   `json:"content_hash,omitempty" jsonschema:"cached audio SHA-256 from lookup; re-retrieves stored URL or opens stored local path"`
	Podcast         string   `json:"podcast,omitempty" jsonschema:"optional show or podcast name override for clip folder naming"`
	Episode         string   `json:"episode,omitempty" jsonschema:"optional episode title override for clip folder naming"`
	Query           string   `json:"query,omitempty" jsonschema:"topic or quote snippet to locate; omit when start_seconds and end_seconds are set"`
	StartSeconds    *float64 `json:"start_seconds,omitempty" jsonschema:"explicit clip start in seconds"`
	EndSeconds      *float64 `json:"end_seconds,omitempty" jsonschema:"explicit clip end in seconds"`
	MaxDurationS    float64  `json:"max_duration_s,omitempty" jsonschema:"optional soft duration cap in seconds for query clips"`
	PadBeforeS      float64  `json:"pad_before_s,omitempty" jsonschema:"optional seconds to keep before the resolved span"`
	PadAfterS       float64  `json:"pad_after_s,omitempty" jsonschema:"optional seconds to keep after the resolved span"`
	SnapToSilence   *bool    `json:"snap_to_silence,omitempty" jsonschema:"snap cut edges to nearby silence (default true)"`
	Model           string   `json:"model,omitempty" jsonschema:"upstream ASR model id (default cohere-nano)"`
	Language        string   `json:"language,omitempty" jsonschema:"optional ISO language code or auto"`
	TranscriptMode  string   `json:"transcript_mode,omitempty" jsonschema:"verbatim (default) or clean"`
	SummarizerModel string   `json:"summarizer_model,omitempty" jsonschema:"optional local model id used for query clips"`
}

type digestArgs struct {
	Source          string `json:"source" jsonschema:"local file path or audio URL (redirects followed)"`
	Podcast         string `json:"podcast,omitempty" jsonschema:"optional show or podcast name stored for lookup"`
	Episode         string `json:"episode,omitempty" jsonschema:"optional episode title stored for lookup"`
	Model           string `json:"model,omitempty" jsonschema:"upstream ASR model id (default cohere-nano)"`
	Language        string `json:"language,omitempty" jsonschema:"optional ISO language code or auto"`
	TranscriptMode  string `json:"transcript_mode,omitempty" jsonschema:"verbatim (default) or clean"`
	SummarizerModel string `json:"summarizer_model,omitempty" jsonschema:"optional local summarizer model id (default MCP_SUMMARIZER_MODEL or auto-detected)"`
}

type lookupArgs struct {
	ContentHash string `json:"content_hash,omitempty" jsonschema:"exact audio SHA-256 content hash"`
	Source      string `json:"source,omitempty" jsonschema:"exact stored source URL or local path"`
	Podcast     string `json:"podcast,omitempty" jsonschema:"substring match against podcast name or slug"`
	Episode     string `json:"episode,omitempty" jsonschema:"substring match against episode name or slug"`
	Query       string `json:"query,omitempty" jsonschema:"free-text substring match across stored podcast, episode, tags, and source"`
	Limit       int    `json:"limit,omitempty" jsonschema:"maximum rows to return (default 20, max 100)"`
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
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "clip",
		Description: "Extract one short-lived (30m) speech MP3 from a transcribed recording by source or cached content_hash. Use query to locate and verify a quote or topic, or start_seconds and end_seconds for an explicit range. Returns a file path, clip text, and the chosen times.",
	}, s.handleClip)
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "digest",
		Description: "Build a full summary, an abbreviated summary, and a short-lived (30m) MP3 with ads and filler removed. Reuses cached transcripts, word timestamps, summaries, and keep ranges for 30 days. Does not run on transcribe.",
	}, s.handleDigest)
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "lookup",
		Description: "Search cached audio metadata by podcast, episode, source, or content_hash. Returns stored source references and whether transcripts, word timestamps, digests, or clips are cached.",
	}, s.handleLookup)

	var mcpHandler http.Handler = mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return mcpServer
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	// MCP Streamable HTTP MUST reject disallowed Origin headers (DNS rebinding).
	// Missing Origin (curl / most native clients) remains allowed.
	mcpHandler = withOriginProtection(mcpHandler, cfg.AllowedOrigins, log)
	s.mux.Handle("/mcp", mcpHandler)
	s.mux.Handle("/mcp/", mcpHandler)
	return s
}

// withOriginProtection wraps h with Go's CrossOriginProtection.
// Same-origin (Origin host matches Host) is always allowed; cfgTrusted lists
// additional absolute Origins (e.g. https://app.example.com).
func withOriginProtection(h http.Handler, trusted []string, log *slog.Logger) http.Handler {
	protection := http.NewCrossOriginProtection()
	for _, origin := range trusted {
		if err := protection.AddTrustedOrigin(origin); err != nil {
			log.Error("ignoring invalid trusted origin", "origin", origin, "err", err)
			continue
		}
	}
	return protection.Handler(h)
}

func (s *Server) handleClip(ctx context.Context, _ *mcp.CallToolRequest, args clipArgs) (*mcp.CallToolResult, any, error) {
	snap := true
	if args.SnapToSilence != nil {
		snap = *args.SnapToSilence
	}
	out, err := s.svc.Clip(ctx, transcribe.ClipRequest{
		Source:          args.Source,
		ContentHash:     args.ContentHash,
		Podcast:         args.Podcast,
		Episode:         args.Episode,
		Model:           args.Model,
		Language:        args.Language,
		TranscriptMode:  args.TranscriptMode,
		SummarizerModel: args.SummarizerModel,
		Query:           args.Query,
		StartSeconds:    args.StartSeconds,
		EndSeconds:      args.EndSeconds,
		MaxDurationS:    args.MaxDurationS,
		PadBeforeS:      args.PadBeforeS,
		PadAfterS:       args.PadAfterS,
		SnapToSilence:   snap,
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

func (s *Server) handleLookup(ctx context.Context, _ *mcp.CallToolRequest, args lookupArgs) (*mcp.CallToolResult, any, error) {
	out, err := s.svc.Lookup(ctx, transcribe.MetadataQuery{
		ContentHash: args.ContentHash,
		Source:      args.Source,
		Podcast:     args.Podcast,
		Episode:     args.Episode,
		Query:       args.Query,
		Limit:       args.Limit,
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

func (s *Server) handleDigest(ctx context.Context, _ *mcp.CallToolRequest, args digestArgs) (*mcp.CallToolResult, any, error) {
	out, err := s.svc.Digest(ctx, transcribe.DigestRequest{
		Source:          args.Source,
		Podcast:         args.Podcast,
		Episode:         args.Episode,
		Model:           args.Model,
		Language:        args.Language,
		TranscriptMode:  args.TranscriptMode,
		SummarizerModel: args.SummarizerModel,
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

func (s *Server) handleCaptions(ctx context.Context, _ *mcp.CallToolRequest, args transcribeArgs) (*mcp.CallToolResult, any, error) {
	out, err := s.svc.Captions(ctx, transcribe.Request{
		Source:         args.Source,
		Model:          args.Model,
		Language:       args.Language,
		TranscriptMode: args.TranscriptMode,
		Podcast:        args.Podcast,
		Episode:        args.Episode,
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
		Podcast:        args.Podcast,
		Episode:        args.Episode,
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
	sweepCtx, cancelSweep := context.WithCancel(context.Background())
	defer cancelSweep()
	if audio := s.svc.AudioStore(); audio != nil {
		_, _ = audio.CleanupExpired()
		audio.StartSweeper(sweepCtx, time.Minute)
	}
	s.log.Info("listening",
		"addr", s.cfg.Listen,
		"cohere_base_url", s.cfg.BaseURL,
		"model", s.cfg.Model,
		"mcp", fmt.Sprintf("http://%s/mcp", trimListen(s.cfg.Listen)),
		"allowed_origins", s.cfg.AllowedOrigins,
		"cache_enabled", s.cacheReady,
		"cache_db", s.cfg.CacheDB,
		"cache_ttl_days", s.cfg.CacheTTLDays,
		"summarizer_base_url", s.cfg.SummarizerBaseURL,
		"digest_audio_dir", s.cfg.DigestAudioDir,
		"digest_audio_ttl_min", s.cfg.DigestAudioTTLMinutes,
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
