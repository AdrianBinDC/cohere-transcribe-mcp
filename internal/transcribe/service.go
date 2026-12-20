// Package transcribe orchestrates resolve → probe → optional split → Cohere POSTs.
package transcribe

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/clip"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/cohere"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/config"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/digest"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/logging"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/media"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/summarizer"
)

// Progress reports coarse pipeline status to the MCP client (optional).
// done/total use the same units; total may be 0 when unknown.
type Progress func(done, total float64, message string)

// Request is the MCP tool input.
type Request struct {
	Source         string
	ContentHash    string
	Model          string
	Language       string
	TranscriptMode string
	Podcast        string
	Episode        string
	OnProgress     Progress
}

// ClipRequest is the MCP tool input for clip.
type ClipRequest struct {
	Source          string
	ContentHash     string
	Podcast         string
	Episode         string
	Model           string
	Language        string
	TranscriptMode  string
	SummarizerModel string
	Query           string
	StartSeconds    *float64
	EndSeconds      *float64
	MaxDurationS    float64
	PadBeforeS      float64
	PadAfterS       float64
	SnapToSilence   bool
	OnProgress      Progress
}

// DigestRequest is the MCP tool input for digest.
type DigestRequest struct {
	Source          string
	ContentHash     string
	Podcast         string
	Episode         string
	Model           string
	Language        string
	TranscriptMode  string
	SummarizerModel string
	OnProgress      Progress
}

// Result is returned to the MCP client.
type Result struct {
	Text            string  `json:"text"`
	DurationSeconds float64 `json:"duration_seconds"`
	Language        string  `json:"language,omitempty"`
	ContentHash     string  `json:"content_hash,omitempty"`
	Model           string  `json:"model"`
	Chunks          int     `json:"chunks,omitempty"`
	CacheHit        bool    `json:"cache_hit,omitempty"`
}

// Service is the sync transcription pipeline.
type Service struct {
	cfg          config.Config
	log          *slog.Logger
	client       *cohere.Client
	summarizer   digest.Summarizer
	audioStore   *digest.AudioStore
	mediaOps     digest.MediaOps
	clipMediaOps clip.MediaOps
	store        Store
	sem          chan struct{}
	inflight     atomic.Int32
}

// New builds a Service with a concurrency semaphore. store may be nil.
func New(cfg config.Config, log *slog.Logger, store Store) *Service {
	if log == nil {
		log = slog.Default()
	}
	if cfg.MaxInFlight < 1 {
		cfg.MaxInFlight = 1
	}
	return &Service{
		cfg: cfg,
		log: log,
		client: &cohere.Client{
			BaseURL:    cfg.BaseURL,
			HTTPClient: &http.Client{Timeout: cfg.HTTPTimeout},
			Log:        log,
		},
		summarizer: &summarizer.Client{
			BaseURL:    cfg.SummarizerBaseURL,
			Model:      cfg.SummarizerModel,
			APIKey:     cfg.SummarizerAPIKey,
			HTTPClient: &http.Client{Timeout: cfg.HTTPTimeout},
			Log:        log,
		},
		audioStore: digest.NewAudioStore(cfg.DigestAudioDir, cfg.DigestAudioTTL()),
		store:      store,
		sem:        make(chan struct{}, cfg.MaxInFlight),
	}
}

// AudioStore returns the short-lived digest MP3 store.
func (s *Service) AudioStore() *digest.AudioStore {
	return s.audioStore
}

type chunkOut struct {
	text     string
	duration float64
	language string
}

type fileWords struct {
	svc *Service
}

func (f fileWords) Words(ctx context.Context, path, model, language, transcriptMode string) ([]captions.Word, error) {
	words, _, err := f.svc.wordsForFile(ctx, path, model, language, transcriptMode, nil, "")
	return words, err
}

func (f fileWords) TranscribeVerbose(ctx context.Context, path, model, language, transcriptMode string) (*digest.TranscriptData, error) {
	res, _, err := f.svc.verboseForFile(ctx, path, model, language, transcriptMode, nil, "")
	return res, err
}

type lazyWordSource struct {
	svc        *Service
	prep       *preparedSource
	onProgress Progress
	requestID  string
	stats      *queueStats
}

func (l lazyWordSource) Words(ctx context.Context, _, model, language, transcriptMode string) ([]captions.Word, error) {
	path, err := l.prep.EnsureAudio(ctx)
	if err != nil {
		return nil, err
	}
	words, qs, err := l.svc.wordsForFile(ctx, path, model, language, transcriptMode, l.onProgress, l.requestID)
	if l.stats != nil {
		*l.stats = qs
	}
	return words, err
}

func errKind(err error) string {
	switch {
	case errors.Is(err, ErrMetadataNotFound):
		return "metadata_not_found"
	case errors.Is(err, ErrContentChanged):
		return "content_changed"
	case errors.Is(err, ErrMetadataDisabled):
		return "metadata_disabled"
	default:
		return logging.ErrKind(err)
	}
}

type queueStats struct {
	totalMs int64
	maxMs   int64
}

func aggregateQueues(qs []int64) queueStats {
	var out queueStats
	for _, q := range qs {
		out.totalMs += q
		if q > out.maxMs {
			out.maxMs = q
		}
	}
	return out
}

func (s *Service) acquireSem(ctx context.Context, requestID string, chunk int) (int64, func(), error) {
	start := time.Now()
	select {
	case s.sem <- struct{}{}:
		queueMs := time.Since(start).Milliseconds()
		if queueMs >= logging.SlowLeafWarnMs {
			args := []any{"chunk", chunk, "queue_ms", queueMs}
			if requestID != "" {
				args = append([]any{"request_id", requestID}, args...)
			}
			s.log.Debug("semaphore wait", args...)
		}
		return queueMs, func() { <-s.sem }, nil
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
}

type transcriptCacheAdapter struct {
	store       Store
	source      string
	contentHash string
	model       string
}

func (a transcriptCacheAdapter) GetTranscript(ctx context.Context, key string) (string, float64, bool, error) {
	if a.store == nil {
		return "", 0, false, nil
	}
	ent, ok, err := a.store.Get(ctx, key)
	if err != nil || !ok {
		return "", 0, false, err
	}
	return ent.Text, ent.DurationSeconds, true, nil
}

func (a transcriptCacheAdapter) PutTranscript(ctx context.Context, key, text string, durationS float64, language string) error {
	if a.store == nil || strings.TrimSpace(text) == "" {
		return nil
	}
	return a.store.Put(ctx, Entry{
		Key:             key,
		Source:          a.source,
		ContentHash:     a.contentHash,
		Text:            text,
		DurationSeconds: durationS,
		Language:        language,
		Model:           a.model,
		Chunks:          1,
	})
}

func (s *Service) wordsForFile(ctx context.Context, path, model, language, transcriptMode string, onProgress Progress, requestID string) ([]captions.Word, queueStats, error) {
	res, qs, err := s.verboseForFile(ctx, path, model, language, transcriptMode, onProgress, requestID)
	if err != nil {
		return nil, qs, err
	}
	return res.Words, qs, nil
}

func (s *Service) verboseForFile(ctx context.Context, path, model, language, transcriptMode string, onProgress Progress, requestID string) (*digest.TranscriptData, queueStats, error) {
	probe, err := media.ProbeFile(ctx, s.log, path)
	if err != nil {
		probe = &media.Probe{}
	}
	files := []string{path}
	var cleanup string
	if media.NeedsSplit(probe, s.cfg.MaxDurationS, s.cfg.MaxFileSizeMB) {
		reportProgress(onProgress, 0, 0, "splitting long audio")
		dir, err := os.MkdirTemp("", "ctm-caption-split-*")
		if err != nil {
			return nil, queueStats{}, fmt.Errorf("split: %w", err)
		}
		cleanup = dir
		parts, err := media.SplitSilence(ctx, s.log, path, dir, s.cfg.MaxDurationS)
		if err != nil {
			_ = os.RemoveAll(dir)
			return nil, queueStats{}, err
		}
		files = parts
	}
	if cleanup != "" {
		defer func() { _ = os.RemoveAll(cleanup) }()
	}
	reportProgress(onProgress, 0, float64(len(files)), fmt.Sprintf("transcribing %d chunk(s)", len(files)))
	return s.verboseFiles(ctx, files, model, language, transcriptMode, probe, onProgress, requestID)
}

func (s *Service) verboseFiles(ctx context.Context, files []string, model, language, transcriptMode string, probe *media.Probe, onProgress Progress, requestID string) (*digest.TranscriptData, queueStats, error) {
	var queueMu sync.Mutex
	var queueMs []int64
	chunks := make([][]captions.Word, len(files))
	durations := make([]float64, len(files))
	texts := make([]string, len(files))
	langs := make([]string, len(files))

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(s.cfg.MaxInFlight)
	var completed atomic.Int32
	total := float64(len(files))

	for i, f := range files {
		i, f := i, f
		g.Go(func() error {
			res, err := func() (*cohere.VerboseResult, error) {
				qms, release, aerr := s.acquireSem(gctx, requestID, i)
				if aerr != nil {
					return nil, aerr
				}
				defer release()
				queueMu.Lock()
				queueMs = append(queueMs, qms)
				queueMu.Unlock()
				s.inflight.Add(1)
				defer s.inflight.Add(-1)

				return s.client.TranscribeVerbose(gctx, cohere.TranscribeRequest{
					FilePath:       f,
					Model:          model,
					Language:       language,
					TranscriptMode: transcriptMode,
				})
			}()
			if err != nil {
				return err
			}

			chunks[i] = res.Words
			texts[i] = strings.TrimSpace(res.Text)
			langs[i] = res.Language

			dur := res.Duration
			if part, err := media.ProbeFile(gctx, s.log, f); err == nil && part.DurationS > 0 {
				dur = part.DurationS
			}
			durations[i] = dur

			n := completed.Add(1)
			reportProgress(onProgress, float64(n), total, fmt.Sprintf("transcribed chunk %d/%d", n, len(files)))
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, aggregateQueues(queueMs), err
	}

	nonEmptyTexts := make([]string, 0, len(files))
	var totalDur float64
	var lang string
	for i := range files {
		if texts[i] != "" {
			nonEmptyTexts = append(nonEmptyTexts, texts[i])
		}
		totalDur += durations[i]
		if langs[i] != "" {
			lang = langs[i]
		}
	}
	if totalDur == 0 && probe != nil {
		totalDur = probe.DurationS
	}
	var words []captions.Word
	if len(files) == 1 {
		words = chunks[0]
	} else {
		words = captions.JoinChunks(chunks, durations)
	}
	return &digest.TranscriptData{
		Text:            strings.TrimSpace(strings.Join(nonEmptyTexts, " ")),
		DurationSeconds: totalDur,
		Language:        lang,
		Words:           words,
	}, aggregateQueues(queueMs), nil
}

// Digest builds a full summary, abbreviated summary, and short-lived (30m) MP3.
func (s *Service) Digest(ctx context.Context, req DigestRequest) (*digest.Result, error) {
	requestID := fmt.Sprintf("%d", time.Now().UnixNano())
	start := time.Now()

	model := req.Model
	if model == "" {
		model = s.cfg.Model
	}
	s.log.Info("digest start",
		"request_id", requestID,
		"has_source", strings.TrimSpace(req.Source) != "",
		"has_content_hash", strings.TrimSpace(req.ContentHash) != "",
		"model", model,
	)
	dlStart := time.Now()
	prep, err := s.prepareSource(ctx, "digest", req.Source, req.ContentHash, req.Podcast, req.Episode, requestID)
	if err != nil {
		s.log.Error("digest", "request_id", requestID, "stage", "resolve", "err", err)
		return nil, err
	}
	defer prep.Cleanup()
	downloadMS := time.Since(dlStart).Milliseconds()

	contentHash := prep.contentHash
	transcriptKey := CacheKey(contentHash, model, req.Language, req.TranscriptMode)

	wordCache := s.wordCacheFor(contentHash)
	digestStore := s.digestStoreFor(contentHash)
	var transcriptCache digest.TranscriptCache
	if s.store != nil {
		transcriptCache = transcriptCacheAdapter{
			store:       s.store,
			source:      prep.sourceHint,
			contentHash: contentHash,
			model:       model,
		}
	}

	out, err := digest.Run(ctx, digest.Request{
		Path:                 prep.ImmediatePath(),
		KnownDurationSeconds: prep.meta.DurationSeconds,
		EnsureAudio:          prep.EnsureAudio,
		ContentHash:          contentHash,
		TranscriptKey:        transcriptKey,
		Model:                model,
		Language:             req.Language,
		TranscriptMode:       req.TranscriptMode,
		SummarizerModel:      req.SummarizerModel,
		AudioBitrateKbps:     s.cfg.DigestAudioBitrateKbps,
		Transcripts:          transcriptCache,
		Words:                wordCache,
		Digests:              digestStore,
		Audio:                s.audioStore,
		ASR:                  fileWords{svc: s},
		Summarizer:           s.summarizer,
		Media:                s.mediaOps,
		Progress:             digest.Progress(req.OnProgress),
		Log:                  s.log,
		RequestID:            requestID,
	})
	if err != nil {
		s.log.Error("digest", "request_id", requestID, "stage", "run", "error_kind", errKind(err), "duration_ms", time.Since(start).Milliseconds(), "err", err)
		return nil, err
	}
	if out.OriginalDurationSeconds > 0 && prep.HasResolved() {
		s.recordMetadata(ctx, prep.resolved, prep.sourceHint, contentHash, out.OriginalDurationSeconds, req.Podcast, req.Episode)
	}
	sourceKind, host, _ := prep.SourceInfo()
	if host == "" && prep.meta.SourceURL != "" {
		if u, perr := url.Parse(prep.meta.SourceURL); perr == nil {
			host = u.Host
		}
	}
	s.log.Info("digest done",
		"request_id", requestID,
		"content_hash", logging.ShortHash(contentHash),
		"source_kind", sourceKind,
		"host", host,
		"orig_duration_s", out.OriginalDurationSeconds,
		"abbrev_duration_s", out.AbbreviatedDurationSeconds,
		"keep_ranges", len(out.KeepRanges),
		"download_ms", downloadMS,
		"asr_ms", out.Timings.ASRMs,
		"full_summary_ms", out.Timings.FullSummaryMs,
		"keep_ranges_ms", out.Timings.KeepRangesMs,
		"silence_ms", out.Timings.SilenceMs,
		"audio_cut_ms", out.Timings.AudioCutMs,
		"abbrev_summary_ms", out.Timings.AbbrevMs,
		"transcript_cache_hit", out.CacheHits.Transcript,
		"words_cache_hit", out.CacheHits.Words,
		"audio_cache_hit", out.CacheHits.Audio,
		"summary_cache_hit", out.CacheHits.FullSummary,
		"total_ms", time.Since(start).Milliseconds(),
	)
	return out, nil
}

// Clip extracts one contiguous speech MP3 from a source or cached content_hash.
func (s *Service) Clip(ctx context.Context, req ClipRequest) (*clip.Result, error) {
	requestID := fmt.Sprintf("%d", time.Now().UnixNano())
	start := time.Now()
	model := req.Model
	if model == "" {
		model = s.cfg.Model
	}
	s.log.Info("clip start",
		"request_id", requestID,
		"has_source", strings.TrimSpace(req.Source) != "",
		"has_content_hash", strings.TrimSpace(req.ContentHash) != "",
		"has_query", strings.TrimSpace(req.Query) != "",
		"model", model,
	)
	reportProgress(req.OnProgress, 0, 0, "resolving audio source")
	dlStart := time.Now()
	prep, err := s.prepareSource(ctx, "clip", req.Source, req.ContentHash, req.Podcast, req.Episode, requestID)
	if err != nil {
		s.log.Error("clip", "request_id", requestID, "stage", "resolve", "err", err)
		return nil, err
	}
	defer prep.Cleanup()
	downloadMS := time.Since(dlStart).Milliseconds()

	contentHash := prep.contentHash
	transcriptKey := CacheKey(contentHash, model, req.Language, req.TranscriptMode)
	wordCache := s.wordCacheFor(contentHash)
	clipStore := s.clipStoreFor(contentHash)
	var transcriptCache digest.TranscriptCache
	if s.store != nil {
		transcriptCache = transcriptCacheAdapter{
			store:       s.store,
			source:      prep.sourceHint,
			contentHash: contentHash,
			model:       model,
		}
	}

	selector, _ := s.summarizer.(clip.Selector)
	out, err := clip.Run(ctx, clip.Request{
		Path:                 prep.ImmediatePath(),
		KnownDurationSeconds: prep.meta.DurationSeconds,
		EnsureAudio:          prep.EnsureAudio,
		SourceHint:           prep.sourceHint,
		PodcastSlug:          prep.meta.PodcastSlug,
		EpisodeSlug:          prep.meta.EpisodeSlug,
		PodcastHint:          req.Podcast,
		EpisodeHint:          req.Episode,
		ContentHash:          contentHash,
		TranscriptKey:        transcriptKey,
		Model:                model,
		Language:             req.Language,
		TranscriptMode:       req.TranscriptMode,
		SummarizerModel:      req.SummarizerModel,
		AudioBitrateKbps:     s.cfg.DigestAudioBitrateKbps,
		Query:                req.Query,
		StartSeconds:         req.StartSeconds,
		EndSeconds:           req.EndSeconds,
		MaxDurationS:         req.MaxDurationS,
		PadBeforeS:           req.PadBeforeS,
		PadAfterS:            req.PadAfterS,
		SnapToSilence:        req.SnapToSilence,
		RequestID:            requestID,
		Transcripts:          transcriptCache,
		Words:                wordCache,
		Clips:                clipStore,
		Audio:                s.audioStore,
		ASR:                  fileWords{svc: s},
		Selector:             selector,
		Media:                s.clipMediaOps,
		Log:                  s.log,
		Progress:             clip.Progress(req.OnProgress),
	})
	if err != nil {
		s.log.Error("clip", "request_id", requestID, "stage", "run", "error_kind", errKind(err), "duration_ms", time.Since(start).Milliseconds(), "err", err)
		return nil, err
	}
	if out.OriginalDurationSeconds > 0 && prep.meta.DurationSeconds == 0 && prep.HasResolved() {
		s.recordMetadata(ctx, prep.resolved, prep.sourceHint, contentHash, out.OriginalDurationSeconds, req.Podcast, req.Episode)
	}
	sourceKind, host, _ := prep.SourceInfo()
	s.log.Info("clip done",
		"request_id", requestID,
		"source_kind", sourceKind,
		"host", host,
		"start_seconds", out.StartSeconds,
		"end_seconds", out.EndSeconds,
		"duration_s", out.DurationSeconds,
		"verified", out.Verified,
		"download_ms", downloadMS,
		"words_cache_hit", out.CacheHits.Words,
		"clip_cache_hit", out.CacheHits.Clip,
		"audio_cache_hit", out.CacheHits.Audio,
		"total_ms", time.Since(start).Milliseconds(),
	)
	return out, nil
}

// Lookup searches stored audio metadata records and returns cache status for each match.
func (s *Service) Lookup(ctx context.Context, q MetadataQuery) (*LookupResult, error) {
	start := time.Now()
	ms, ok := s.store.(MetadataStore)
	if !ok || ms == nil {
		return nil, ErrMetadataDisabled
	}
	matches, err := ms.SearchMetadata(ctx, q)
	if err != nil {
		s.log.Error("lookup", "duration_ms", time.Since(start).Milliseconds(), "err", err)
		return nil, err
	}
	s.log.Info("lookup",
		"matches", len(matches),
		"duration_ms", time.Since(start).Milliseconds(),
		"has_source", strings.TrimSpace(q.Source) != "",
		"has_content_hash", strings.TrimSpace(q.ContentHash) != "",
		"has_podcast", strings.TrimSpace(q.Podcast) != "",
		"has_episode", strings.TrimSpace(q.Episode) != "",
		"has_query", strings.TrimSpace(q.Query) != "",
	)
	return &LookupResult{Count: len(matches), Matches: matches}, nil
}

// Captions returns SRT and VTT for one source or cached content_hash, reusing cached word timestamps.
func (s *Service) Captions(ctx context.Context, req Request) (*captions.ExportResult, error) {
	requestID := fmt.Sprintf("%d", time.Now().UnixNano())
	start := time.Now()
	model := req.Model
	if model == "" {
		model = s.cfg.Model
	}
	s.log.Info("captions start",
		"request_id", requestID,
		"has_source", strings.TrimSpace(req.Source) != "",
		"has_content_hash", strings.TrimSpace(req.ContentHash) != "",
		"model", model,
	)
	reportProgress(req.OnProgress, 0, 0, "resolving audio source")
	dlStart := time.Now()
	prep, err := s.prepareSource(ctx, "captions", req.Source, req.ContentHash, req.Podcast, req.Episode, requestID)
	if err != nil {
		s.log.Error("captions", "request_id", requestID, "stage", "resolve", "err", err)
		return nil, err
	}
	defer prep.Cleanup()
	downloadMS := time.Since(dlStart).Milliseconds()

	contentHash := prep.contentHash
	key := CacheKey(contentHash, model, req.Language, req.TranscriptMode)

	var captionQueue queueStats
	out, err := captions.Export(ctx, captions.ExportRequest{
		Path:           prep.ImmediatePath(),
		ContentHash:    contentHash,
		Key:            key,
		Model:          model,
		Language:       req.Language,
		TranscriptMode: req.TranscriptMode,
		Cache:          s.wordCacheFor(contentHash),
		From:           lazyWordSource{svc: s, prep: prep, onProgress: req.OnProgress, requestID: requestID, stats: &captionQueue},
		Progress:       captions.Progress(req.OnProgress),
	})
	if err != nil {
		s.log.Error("captions", "request_id", requestID, "stage", "run", "error_kind", errKind(err), "duration_ms", time.Since(start).Milliseconds(), "err", err)
		return nil, err
	}
	s.log.Info("captions done",
		"request_id", requestID,
		"content_hash", logging.ShortHash(contentHash),
		"cache_hit", out.CacheHit,
		"download_ms", downloadMS,
		"cue_count", out.CueCount,
		"queue_ms", captionQueue.totalMs,
		"queue_max_ms", captionQueue.maxMs,
		"total_ms", time.Since(start).Milliseconds(),
	)
	return out, nil
}

// Run executes one transcription job.
func (s *Service) Run(ctx context.Context, req Request) (*Result, error) {
	requestID := fmt.Sprintf("%d", time.Now().UnixNano())
	start := time.Now()

	model := req.Model
	if model == "" {
		model = s.cfg.Model
	}

	s.log.Info("transcribe start",
		"request_id", requestID,
		"stage", "resolve",
		"in_flight", s.inflight.Load(),
		"max_in_flight", s.cfg.MaxInFlight,
	)
	reportProgress(req.OnProgress, 0, 0, "resolving audio source")

	dlStart := time.Now()
	prep, err := s.prepareSource(ctx, "transcribe", req.Source, req.ContentHash, req.Podcast, req.Episode, requestID)
	if err != nil {
		s.log.Error("transcribe", "request_id", requestID, "stage", "resolve", "err", err)
		return nil, err
	}
	defer prep.Cleanup()
	downloadMS := time.Since(dlStart).Milliseconds()

	contentHash := prep.contentHash
	cacheKey := CacheKey(contentHash, model, req.Language, req.TranscriptMode)

	if s.store != nil && contentHash != "" {
		ent, ok, gerr := s.store.Get(ctx, cacheKey)
		if gerr != nil {
			s.log.Warn("transcribe", "request_id", requestID, "stage", "cache_get", "error_kind", errKind(gerr), "duration_ms", time.Since(start).Milliseconds(), "err", gerr)
		} else if ok {
			res := &Result{
				Text:            ent.Text,
				DurationSeconds: ent.DurationSeconds,
				Language:        ent.Language,
				ContentHash:     contentHash,
				Model:           ent.Model,
				Chunks:          ent.Chunks,
				CacheHit:        true,
			}
			if res.Model == "" {
				res.Model = model
			}
			if prep.HasResolved() {
				s.recordMetadata(ctx, prep.resolved, prep.sourceHint, contentHash, res.DurationSeconds, req.Podcast, req.Episode)
			}
			sourceKind, host, byteCount := prep.SourceInfo()
			s.log.Info("transcribe done",
				"request_id", requestID,
				"stage", "cache",
				"source_kind", sourceKind,
				"host", host,
				"bytes", byteCount,
				"audio_duration_s", res.DurationSeconds,
				"download_ms", downloadMS,
				"probe_ms", int64(0),
				"upstream_ms", int64(0),
				"total_ms", time.Since(start).Milliseconds(),
				"chars", len(res.Text),
				"chunks", res.Chunks,
				"cache_hit", true,
				"in_flight", s.inflight.Load(),
			)
			return res, nil
		}
	}

	audioPath, err := prep.EnsureAudio(ctx)
	if err != nil {
		s.log.Error("transcribe", "request_id", requestID, "stage", "retrieve", "err", err)
		return nil, err
	}
	_, _, byteCount := prep.SourceInfo()

	probeStart := time.Now()
	probe := prep.CachedProbe()
	var probeMS int64
	if probe == nil {
		probe, err = media.ProbeFile(ctx, s.log, audioPath)
		probeMS = time.Since(probeStart).Milliseconds()
		if err != nil {
			s.log.Warn("transcribe", "request_id", requestID, "stage", "probe", "err", err)
			probe = &media.Probe{SizeBytes: byteCount}
		}
	}

	files := []string{audioPath}
	if media.NeedsSplit(probe, s.cfg.MaxDurationS, s.cfg.MaxFileSizeMB) {
		s.log.Warn("transcribe", "request_id", requestID, "stage", "split",
			"audio_duration_s", probe.DurationS, "bytes", probe.SizeBytes)
		reportProgress(req.OnProgress, 0, 0, "splitting long audio")
		dir, err := os.MkdirTemp("", "ctm-split-*")
		if err != nil {
			return nil, fmt.Errorf("split: %w", err)
		}
		defer func() { _ = os.RemoveAll(dir) }()
		parts, err := media.SplitSilence(ctx, s.log, audioPath, dir, s.cfg.MaxDurationS)
		if err != nil {
			s.log.Error("transcribe", "request_id", requestID, "stage", "split", "err", err)
			return nil, err
		}
		files = parts
	}

	upStart := time.Now()
	reportProgress(req.OnProgress, 0, float64(len(files)), fmt.Sprintf("transcribing %d chunk(s)", len(files)))
	outs, qstats, err := s.transcribeFiles(ctx, files, req, model, requestID)
	if err != nil {
		return nil, err
	}
	upstreamMS := time.Since(upStart).Milliseconds()

	texts := make([]string, 0, len(outs))
	var totalDur float64
	var lang string
	for _, o := range outs {
		texts = append(texts, o.text)
		totalDur += o.duration
		if o.language != "" {
			lang = o.language
		}
	}
	if totalDur == 0 && probe != nil {
		totalDur = probe.DurationS
	}

	text := strings.TrimSpace(strings.Join(texts, " "))
	res := &Result{
		Text:            text,
		DurationSeconds: totalDur,
		Language:        lang,
		ContentHash:     contentHash,
		Model:           model,
		Chunks:          len(files),
	}

	if s.store != nil && contentHash != "" && text != "" {
		if perr := s.store.Put(ctx, Entry{
			Key:             cacheKey,
			Source:          prep.sourceHint,
			ContentHash:     contentHash,
			Text:            text,
			DurationSeconds: totalDur,
			Language:        lang,
			Model:           model,
			Chunks:          len(files),
		}); perr != nil {
			s.log.Warn("transcribe", "request_id", requestID, "stage", "cache_put", "error_kind", errKind(perr), "duration_ms", time.Since(start).Milliseconds(), "err", perr)
		}
	}
	if contentHash != "" && prep.HasResolved() {
		s.recordMetadata(ctx, prep.resolved, prep.sourceHint, contentHash, totalDur, req.Podcast, req.Episode)
	}

	sourceKind, host, byteCount := prep.SourceInfo()
	s.log.Info("transcribe done",
		"request_id", requestID,
		"stage", "done",
		"source_kind", sourceKind,
		"host", host,
		"bytes", byteCount,
		"audio_duration_s", res.DurationSeconds,
		"download_ms", downloadMS,
		"probe_ms", probeMS,
		"upstream_ms", upstreamMS,
		"total_ms", time.Since(start).Milliseconds(),
		"chars", len(text),
		"chunks", len(files),
		"cache_hit", false,
		"queue_ms", qstats.totalMs,
		"queue_max_ms", qstats.maxMs,
		"in_flight", s.inflight.Load(),
	)
	return res, nil
}

func (s *Service) transcribeFiles(ctx context.Context, files []string, req Request, model, requestID string) ([]chunkOut, queueStats, error) {
	outs := make([]chunkOut, len(files))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(s.cfg.MaxInFlight)
	var completed atomic.Int32
	var queueMu sync.Mutex
	var queueMs []int64
	total := float64(len(files))
	for i, f := range files {
		i, f := i, f
		g.Go(func() error {
			qms, release, aerr := s.acquireSem(gctx, requestID, i)
			if aerr != nil {
				return aerr
			}
			defer release()
			queueMu.Lock()
			queueMs = append(queueMs, qms)
			queueMu.Unlock()
			s.inflight.Add(1)
			defer s.inflight.Add(-1)

			up, status, err := s.client.Transcribe(gctx, cohere.TranscribeRequest{
				FilePath:       f,
				Model:          model,
				Language:       req.Language,
				TranscriptMode: req.TranscriptMode,
			})
			if err != nil {
				s.log.Error("transcribe", "request_id", requestID, "stage", "upstream",
					"upstream_status", status, "chunk", i, "err", err)
				return err
			}
			outs[i] = chunkOut{
				text:     strings.TrimSpace(up.Text),
				duration: up.Duration,
				language: up.Language,
			}
			n := completed.Add(1)
			reportProgress(req.OnProgress, float64(n), total, fmt.Sprintf("transcribed chunk %d/%d", n, len(files)))
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, aggregateQueues(queueMs), err
	}
	return outs, aggregateQueues(queueMs), nil
}

func reportProgress(fn Progress, done, total float64, message string) {
	if fn == nil {
		return
	}
	fn(done, total, message)
}
