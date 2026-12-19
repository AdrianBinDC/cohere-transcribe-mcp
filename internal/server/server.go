// Package server exposes /healthz and streamable HTTP MCP.
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/cache"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/clip"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/config"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/digest"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/logging"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/skills"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/transcribe"
)

func boolPtr(v bool) *bool {
	return &v
}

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
	Source         string `json:"source,omitempty" jsonschema:"local file path or audio URL (redirects followed); omit when content_hash is set"`
	ContentHash    string `json:"content_hash,omitempty" jsonschema:"cached audio SHA-256 from lookup or a prior tool result; serves cache hits without re-downloading"`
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
	Source          string `json:"source,omitempty" jsonschema:"local file path or audio URL (redirects followed); omit when content_hash is set"`
	ContentHash     string `json:"content_hash,omitempty" jsonschema:"cached audio SHA-256 from lookup or a prior tool result; serves cache hits without re-downloading"`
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
		db, err := cache.Open(cfg.CacheDB, cfg.CacheTTL(), log)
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

	// Catalog is fixed at process start: no listChanged notifications, no MCP logging.
	// Positive ttlMs lets hosts cache discover/tools/list (and other cacheable results).
	const catalogTTLMs = 300_000 // 5 minutes
	caps := &mcp.ServerCapabilities{
		Tools: &mcp.ToolCapabilities{ListChanged: false},
	}
	caps.AddExtension(skills.ExtensionID, map[string]any{})
	mcpServer := mcp.NewServer(&mcp.Implementation{
		Name:    "cohere-transcribe-mcp",
		Title:   "Cohere Transcribe MCP",
		Version: "0.1.0",
	}, &mcp.ServerOptions{
		Capabilities: caps,
		SetCacheable: func(_ context.Context, _ mcp.Request, c *mcp.Cacheable) {
			c.TTLMs = catalogTTLMs
			c.CacheScope = "public"
		},
	})
	registerSkills(mcpServer)
	// readOnly: SQLite cache only; openWorld: fetches URL/path audio; idempotent when cache keys match.
	mcp.AddTool(mcpServer, &mcp.Tool{
		Title:       "Transcribe audio",
		Name:        "transcribe",
		Description: "Transcribe audio from a local path, URL, or cached content_hash via Cohere Transcribe. Returns raw transcript text, duration, and content_hash. Does not summarize.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: boolPtr(true)},
	}, s.handleTranscribe)
	// readOnly: cache timestamps only; openWorld: same audio source as transcribe.
	mcp.AddTool(mcpServer, &mcp.Tool{
		Title:       "Build captions",
		Name:        "captions",
		Description: "Build SRT and WebVTT captions from word timestamps by source or cached content_hash. Reuses cached timestamps when present without re-downloading. Does not change transcribe.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: boolPtr(true)},
	}, s.handleCaptions)
	// Writes a short-lived clip MP3; idempotent when clip/audio cache keys match; not destructive.
	mcp.AddTool(mcpServer, &mcp.Tool{
		Title:       "Extract audio clip",
		Name:        "clip",
		Description: "Extract one short-lived (30m) speech MP3 from a transcribed recording by source or cached content_hash. Use query to locate and verify a quote or topic, or start_seconds and end_seconds for an explicit range. Returns a file path, clip text, content_hash, and the chosen times.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, IdempotentHint: true, OpenWorldHint: boolPtr(true), DestructiveHint: boolPtr(false)},
	}, s.handleClip)
	// Writes a short-lived digest MP3; idempotent when cache keys match; not destructive.
	mcp.AddTool(mcpServer, &mcp.Tool{
		Title:       "Digest audio",
		Name:        "digest",
		Description: "Build a full summary, an abbreviated summary, and a short-lived (30m) MP3 with ads and filler removed from a source or cached content_hash. Reuses cached transcripts, word timestamps, summaries, and keep ranges for 30 days without re-downloading on cache hits. Does not run on transcribe.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, IdempotentHint: true, OpenWorldHint: boolPtr(true), DestructiveHint: boolPtr(false)},
	}, s.handleDigest)
	// readOnly: SQLite metadata search only; closed world (no network IO).
	mcp.AddTool(mcpServer, &mcp.Tool{
		Title:       "Lookup cached audio",
		Name:        "lookup",
		Description: "Search cached audio metadata by podcast, episode, source, or content_hash. Returns stored source references and whether transcripts, word timestamps, digests, or clips are cached.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: boolPtr(false)},
	}, s.handleLookup)

	var mcpHandler http.Handler = mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return mcpServer
	}, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 cfg.JSONResponse, // default false → SSE progress + cancel-on-disconnect
		PropagateRequestCancellation: true,
	})
	// MCP Streamable HTTP MUST reject disallowed Origin headers (DNS rebinding).
	// Missing Origin (curl / most native clients) remains allowed.
	mcpHandler = withOriginRejectionLogging(withOriginProtection(mcpHandler, cfg.AllowedOrigins, log), log)
	s.mux.Handle("/mcp", mcpHandler)
	s.mux.Handle("/mcp/", mcpHandler)
	log.Info("configuration loaded",
		"listen", cfg.Listen,
		"model", cfg.Model,
		"http_timeout_ms", cfg.HTTPTimeout.Milliseconds(),
		"cache_enabled", cfg.CacheEnabled,
		"cache_db", cfg.CacheDB,
		"cache_ttl_days", cfg.CacheTTLDays,
		"digest_audio_dir", cfg.DigestAudioDir,
		"digest_audio_ttl_min", cfg.DigestAudioTTLMinutes,
		"max_in_flight", cfg.MaxInFlight,
		"log_level", cfg.LogLevel.String(),
		"log_format", cfg.LogFormat,
	)
	return s
}

func (s *Server) logToolCall(tool string, start time.Time, result *mcp.CallToolResult, err error) {
	requestID := fmt.Sprintf("%d", time.Now().UnixNano())
	logging.WithRequest(s.log, requestID, tool).Debug("mcp tool call",
		"duration_ms", time.Since(start).Milliseconds(),
		"is_error", err != nil || (result != nil && result.IsError),
	)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func withOriginRejectionLogging(h http.Handler, log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		h.ServeHTTP(rec, r)
		if rec.status == http.StatusForbidden {
			log.Warn("origin rejected", "duration_ms", time.Since(start).Milliseconds())
		}
	})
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

func (s *Server) handleClip(ctx context.Context, req *mcp.CallToolRequest, args clipArgs) (*mcp.CallToolResult, *clip.Result, error) {
	start := time.Now()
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
		OnProgress:      mcpProgress(ctx, req),
	})
	if err != nil {
		result := &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
			IsError: true,
		}
		s.logToolCall("clip", start, result, err)
		return result, nil, nil
	}
	payload, _ := json.MarshalIndent(out, "", "  ")
	result := &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(payload)}},
	}
	s.logToolCall("clip", start, result, nil)
	return result, out, nil
}

func (s *Server) handleLookup(ctx context.Context, _ *mcp.CallToolRequest, args lookupArgs) (*mcp.CallToolResult, *transcribe.LookupResult, error) {
	start := time.Now()
	out, err := s.svc.Lookup(ctx, transcribe.MetadataQuery{
		ContentHash: args.ContentHash,
		Source:      args.Source,
		Podcast:     args.Podcast,
		Episode:     args.Episode,
		Query:       args.Query,
		Limit:       args.Limit,
	})
	if err != nil {
		result := &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
			IsError: true,
		}
		s.logToolCall("lookup", start, result, err)
		return result, nil, nil
	}
	payload, _ := json.MarshalIndent(out, "", "  ")
	result := &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(payload)}},
	}
	s.logToolCall("lookup", start, result, nil)
	return result, out, nil
}

func (s *Server) handleDigest(ctx context.Context, req *mcp.CallToolRequest, args digestArgs) (*mcp.CallToolResult, *digest.Result, error) {
	start := time.Now()
	out, err := s.svc.Digest(ctx, transcribe.DigestRequest{
		Source:          args.Source,
		ContentHash:     args.ContentHash,
		Podcast:         args.Podcast,
		Episode:         args.Episode,
		Model:           args.Model,
		Language:        args.Language,
		TranscriptMode:  args.TranscriptMode,
		SummarizerModel: args.SummarizerModel,
		OnProgress:      mcpProgress(ctx, req),
	})
	if err != nil {
		result := &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
			IsError: true,
		}
		s.logToolCall("digest", start, result, err)
		return result, nil, nil
	}
	payload, _ := json.MarshalIndent(out, "", "  ")
	result := &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(payload)}},
	}
	s.logToolCall("digest", start, result, nil)
	return result, out, nil
}

func (s *Server) handleCaptions(ctx context.Context, req *mcp.CallToolRequest, args transcribeArgs) (*mcp.CallToolResult, *captions.ExportResult, error) {
	start := time.Now()
	out, err := s.svc.Captions(ctx, transcribe.Request{
		Source:         args.Source,
		ContentHash:    args.ContentHash,
		Model:          args.Model,
		Language:       args.Language,
		TranscriptMode: args.TranscriptMode,
		Podcast:        args.Podcast,
		Episode:        args.Episode,
		OnProgress:     mcpProgress(ctx, req),
	})
	if err != nil {
		result := &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
			IsError: true,
		}
		s.logToolCall("captions", start, result, err)
		return result, nil, nil
	}
	payload, _ := json.MarshalIndent(out, "", "  ")
	result := &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(payload)}},
	}
	s.logToolCall("captions", start, result, nil)
	return result, out, nil
}

func (s *Server) handleTranscribe(ctx context.Context, req *mcp.CallToolRequest, args transcribeArgs) (*mcp.CallToolResult, *transcribe.Result, error) {
	start := time.Now()
	out, err := s.svc.Run(ctx, transcribe.Request{
		Source:         args.Source,
		ContentHash:    args.ContentHash,
		Model:          args.Model,
		Language:       args.Language,
		TranscriptMode: args.TranscriptMode,
		Podcast:        args.Podcast,
		Episode:        args.Episode,
		OnProgress:     mcpProgress(ctx, req),
	})
	if err != nil {
		result := &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
			IsError: true,
		}
		s.logToolCall("transcribe", start, result, err)
		return result, nil, nil
	}
	payload, _ := json.MarshalIndent(out, "", "  ")
	result := &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(payload)}},
	}
	s.logToolCall("transcribe", start, result, nil)
	return result, out, nil
}

// mcpProgress bridges pipeline callbacks to notifications/progress when the
// client supplied a progressToken. No token → no notifications (MCP MUST).
func mcpProgress(ctx context.Context, req *mcp.CallToolRequest) transcribe.Progress {
	if req == nil || req.Session == nil || req.Params == nil {
		return nil
	}
	token := req.Params.GetProgressToken()
	if token == nil {
		return nil
	}
	session := req.Session
	return func(done, total float64, message string) {
		_ = session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
			ProgressToken: token,
			Progress:      done,
			Total:         total,
			Message:       message,
		})
	}
}

type listSkillsParams struct {
	mcp.ParamsBase
	Cursor string `json:"cursor,omitempty"`
}

type getSkillParams struct {
	mcp.ParamsBase
	URI string `json:"uri"`
}

type listSkillsResult struct {
	mcp.ResultBase
	ResultType string         `json:"resultType"`
	Skills     []skills.Entry `json:"skills"`
	TTLMs      int            `json:"ttlMs"`
	CacheScope string         `json:"cacheScope"`
	NextCursor string         `json:"nextCursor,omitempty"`
}

type getSkillResult struct {
	mcp.ResultBase
	ResultType string       `json:"resultType"`
	Skill      skills.Entry `json:"skill"`
	TTLMs      int          `json:"ttlMs"`
	CacheScope string       `json:"cacheScope"`
}

func registerSkills(mcpServer *mcp.Server) {
	for _, f := range skills.AllFiles() {
		file := f
		mcpServer.AddResource(&mcp.Resource{
			URI:         file.URI,
			Name:        skills.SkillName,
			Title:       "Cohere Transcribe skill",
			Description: "Workflow guidance for cohere-transcribe MCP tools.",
			MIMEType:    file.MIMEType,
			Size:        int64(file.Size),
		}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			got, ok := skills.Read(req.Params.URI)
			if !ok {
				return nil, mcp.ResourceNotFoundError(req.Params.URI)
			}
			return &mcp.ReadResourceResult{
				Contents: []*mcp.ResourceContents{{
					URI:      got.URI,
					MIMEType: got.MIMEType,
					Text:     string(got.Bytes),
				}},
				Cacheable: mcp.Cacheable{TTLMs: skills.CacheTTLMs, CacheScope: "public"},
			}, nil
		})
	}

	if err := mcp.AddReceivingCustomMethod(mcpServer, "skills/list",
		func(_ context.Context, _ *mcp.ServerSession, _ *listSkillsParams) (*listSkillsResult, error) {
			return &listSkillsResult{
				ResultType: "complete",
				Skills:     skills.List(),
				TTLMs:      skills.CacheTTLMs,
				CacheScope: "public",
			}, nil
		}); err != nil {
		panic(fmt.Sprintf("register skills/list: %v", err))
	}
	if err := mcp.AddReceivingCustomMethod(mcpServer, "skills/get",
		func(_ context.Context, _ *mcp.ServerSession, params *getSkillParams) (*getSkillResult, error) {
			entry, ok := skills.Get(params.URI)
			if !ok {
				return nil, &jsonrpc.Error{
					Code:    jsonrpc.CodeInvalidParams,
					Message: fmt.Sprintf("unknown skill uri %q", params.URI),
				}
			}
			return &getSkillResult{
				ResultType: "complete",
				Skill:      entry,
				TTLMs:      skills.CacheTTLMs,
				CacheScope: "public",
			}, nil
		}); err != nil {
		panic(fmt.Sprintf("register skills/get: %v", err))
	}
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
		"audio_bitrate_kbps", s.cfg.DigestAudioBitrateKbps,
		"json_response", s.cfg.JSONResponse,
		"log_level", s.cfg.LogLevel.String(),
		"log_format", s.cfg.LogFormat,
		"max_in_flight", s.cfg.MaxInFlight,
		"http_timeout_ms", s.cfg.HTTPTimeout.Milliseconds(),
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
