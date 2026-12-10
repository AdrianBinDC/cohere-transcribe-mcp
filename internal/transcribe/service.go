// Package transcribe orchestrates resolve → probe → optional split → Cohere POSTs.
package transcribe

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/cohere"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/config"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/media"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/source"
)

// Request is the MCP tool input.
type Request struct {
	Source         string
	Model          string
	Language       string
	TranscriptMode string
}

// Result is returned to the MCP client.
type Result struct {
	Text            string  `json:"text"`
	DurationSeconds float64 `json:"duration_seconds"`
	Language        string  `json:"language,omitempty"`
	Model           string  `json:"model"`
	Chunks          int     `json:"chunks,omitempty"`
}

// Service is the sync transcription pipeline.
type Service struct {
	cfg      config.Config
	log      *slog.Logger
	client   *cohere.Client
	sem      chan struct{}
	mu       sync.Mutex
	inflight int
}

// New builds a Service with a concurrency semaphore.
func New(cfg config.Config, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		cfg: cfg,
		log: log,
		client: &cohere.Client{
			BaseURL:    cfg.BaseURL,
			HTTPClient: &http.Client{Timeout: cfg.HTTPTimeout},
		},
		sem: make(chan struct{}, cfg.MaxInFlight),
	}
}

// Run executes one transcription job.
func (s *Service) Run(ctx context.Context, req Request) (*Result, error) {
	requestID := fmt.Sprintf("%d", time.Now().UnixNano())
	start := time.Now()

	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s.mu.Lock()
	s.inflight++
	inflight := s.inflight
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inflight--
		s.mu.Unlock()
	}()

	model := req.Model
	if model == "" {
		model = s.cfg.Model
	}

	s.log.Info("transcribe start",
		"request_id", requestID,
		"stage", "resolve",
		"in_flight", inflight,
		"max_in_flight", s.cfg.MaxInFlight,
	)

	dlStart := time.Now()
	resolved, err := source.Resolve(ctx, req.Source, source.Options{
		AudioRoot:     s.cfg.AudioRoot,
		MaxFileSizeMB: s.cfg.MaxFileSizeMB,
	})
	if err != nil {
		s.log.Error("transcribe", "request_id", requestID, "stage", "resolve", "err", err)
		return nil, err
	}
	defer resolved.Cleanup()
	downloadMS := time.Since(dlStart).Milliseconds()

	probeStart := time.Now()
	probe, err := media.ProbeFile(ctx, resolved.Path)
	probeMS := time.Since(probeStart).Milliseconds()
	if err != nil {
		// Probe is best-effort for exotic containers; continue without duration.
		s.log.Warn("transcribe", "request_id", requestID, "stage", "probe", "err", err)
		probe = &media.Probe{SizeBytes: resolved.Bytes}
	}

	files := []string{resolved.Path}
	if media.NeedsSplit(probe, s.cfg.MaxDurationS, s.cfg.MaxFileSizeMB) {
		s.log.Warn("transcribe", "request_id", requestID, "stage", "split",
			"audio_duration_s", probe.DurationS, "bytes", probe.SizeBytes)
		dir, err := os.MkdirTemp("", "ctm-split-*")
		if err != nil {
			return nil, fmt.Errorf("split: %w", err)
		}
		defer func() { _ = os.RemoveAll(dir) }()
		parts, err := media.SplitSilence(ctx, resolved.Path, dir, s.cfg.MaxDurationS)
		if err != nil {
			s.log.Error("transcribe", "request_id", requestID, "stage", "split", "err", err)
			return nil, err
		}
		files = parts
	}

	var texts []string
	var totalDur float64
	var lang string
	upStart := time.Now()
	for i, f := range files {
		up, status, err := s.client.Transcribe(ctx, cohere.TranscribeRequest{
			FilePath:       f,
			Model:          model,
			Language:       req.Language,
			TranscriptMode: req.TranscriptMode,
		})
		if err != nil {
			s.log.Error("transcribe", "request_id", requestID, "stage", "upstream",
				"upstream_status", status, "chunk", i, "err", err)
			return nil, err
		}
		texts = append(texts, strings.TrimSpace(up.Text))
		totalDur += up.Duration
		if up.Language != "" {
			lang = up.Language
		}
	}
	upstreamMS := time.Since(upStart).Milliseconds()
	if totalDur == 0 && probe != nil {
		totalDur = probe.DurationS
	}

	text := strings.TrimSpace(strings.Join(texts, " "))
	res := &Result{
		Text:            text,
		DurationSeconds: totalDur,
		Language:        lang,
		Model:           model,
		Chunks:          len(files),
	}
	s.log.Info("transcribe done",
		"request_id", requestID,
		"stage", "done",
		"source_kind", resolved.SourceKind,
		"host", resolved.Host,
		"bytes", resolved.Bytes,
		"audio_duration_s", res.DurationSeconds,
		"download_ms", downloadMS,
		"probe_ms", probeMS,
		"upstream_ms", upstreamMS,
		"total_ms", time.Since(start).Milliseconds(),
		"chars", len(text),
		"chunks", len(files),
		"in_flight", inflight,
	)
	return res, nil
}
