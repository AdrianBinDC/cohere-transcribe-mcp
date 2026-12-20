package transcribe

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/clip"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/digest"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/logging"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/media"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/source"
)

// Sentinel errors for metadata lookup and content_hash re-retrieval.
var (
	ErrMetadataNotFound = errors.New("no cached metadata found for content_hash")
	ErrContentChanged   = errors.New("re-retrieved audio bytes differ from cached content_hash")
	ErrMetadataDisabled = errors.New("metadata lookup requires SQLite cache to be enabled")
)

// AudioMetadata stores extracted container tags, resolved podcast/episode names,
// and reusable source references keyed by audio SHA-256 content hash.
// Raw audio bytes are never stored.
type AudioMetadata struct {
	ContentHash     string  `json:"content_hash"`
	SourceURL       string  `json:"source_url,omitempty"`
	SourcePath      string  `json:"source_path,omitempty"`
	DurationSeconds float64 `json:"duration_seconds"`
	Title           string  `json:"title,omitempty"`
	Album           string  `json:"album,omitempty"`
	Show            string  `json:"show,omitempty"`
	Artist          string  `json:"artist,omitempty"`
	AlbumArtist     string  `json:"album_artist,omitempty"`
	PodcastName     string  `json:"podcast_name"`
	EpisodeName     string  `json:"episode_name"`
	PodcastSlug     string  `json:"podcast_slug"`
	EpisodeSlug     string  `json:"episode_slug"`
	CreatedAt       int64   `json:"created_at,omitempty"`
	UpdatedAt       int64   `json:"updated_at,omitempty"`
}

// MetadataQuery filters cached audio metadata records.
type MetadataQuery struct {
	ContentHash string
	Source      string
	Podcast     string
	Episode     string
	Query       string
	Limit       int
}

// MetadataMatch is one lookup result combining stored metadata with cache status.
type MetadataMatch struct {
	AudioMetadata
	HasTranscript bool `json:"has_transcript"`
	HasWords      bool `json:"has_words"`
	HasDigest     bool `json:"has_digest"`
	ClipCount     int  `json:"clip_count"`
}

// LookupResult is returned by the lookup MCP tool.
type LookupResult struct {
	Count   int             `json:"count"`
	Matches []MetadataMatch `json:"matches"`
}

// MetadataStore persists and searches audio metadata records.
type MetadataStore interface {
	GetMetadata(ctx context.Context, contentHash string) (AudioMetadata, bool, error)
	UpsertMetadata(ctx context.Context, m AudioMetadata) error
	SearchMetadata(ctx context.Context, q MetadataQuery) ([]MetadataMatch, error)
}

// WordsHashStore is an optional extension of captions.WordCache that records content_hash.
type WordsHashStore interface {
	captions.WordCache
	PutWordsWithHash(ctx context.Context, key, contentHash string, words []captions.Word) error
}

// DigestHashStore is an optional extension of digest.Store that records content_hash.
type DigestHashStore interface {
	digest.Store
	PutDigestWithHash(ctx context.Context, key, contentHash string, rec digest.Record) error
}

// ClipHashStore is an optional extension of clip.Store that records content_hash.
type ClipHashStore interface {
	clip.Store
	PutClipWithHash(ctx context.Context, key, contentHash string, rec clip.Record) error
}

type wordsHashAdapter struct {
	store       WordsHashStore
	contentHash string
}

func (a wordsHashAdapter) GetWords(ctx context.Context, key string) ([]captions.Word, bool, error) {
	return a.store.GetWords(ctx, key)
}

func (a wordsHashAdapter) PutWords(ctx context.Context, key string, words []captions.Word) error {
	return a.store.PutWordsWithHash(ctx, key, a.contentHash, words)
}

type digestHashAdapter struct {
	store       DigestHashStore
	contentHash string
}

func (a digestHashAdapter) GetDigest(ctx context.Context, key string) (digest.Record, bool, error) {
	return a.store.GetDigest(ctx, key)
}

func (a digestHashAdapter) PutDigest(ctx context.Context, key string, rec digest.Record) error {
	return a.store.PutDigestWithHash(ctx, key, a.contentHash, rec)
}

func (a digestHashAdapter) GetLatestDigestByHash(ctx context.Context, contentHash string) (string, digest.Record, bool, error) {
	if lbh, ok := a.store.(digest.LatestByHashStore); ok {
		return lbh.GetLatestDigestByHash(ctx, contentHash)
	}
	return "", digest.Record{}, false, nil
}

type clipHashAdapter struct {
	store       ClipHashStore
	contentHash string
}

func (a clipHashAdapter) GetClip(ctx context.Context, key string) (clip.Record, bool, error) {
	return a.store.GetClip(ctx, key)
}

func (a clipHashAdapter) PutClip(ctx context.Context, key string, rec clip.Record) error {
	return a.store.PutClipWithHash(ctx, key, a.contentHash, rec)
}

func (s *Service) wordCacheFor(contentHash string) captions.WordCache {
	if wh, ok := s.store.(WordsHashStore); ok && contentHash != "" {
		return wordsHashAdapter{store: wh, contentHash: contentHash}
	}
	if wc, ok := s.store.(captions.WordCache); ok {
		return wc
	}
	return nil
}

func (s *Service) digestStoreFor(contentHash string) digest.Store {
	if dh, ok := s.store.(DigestHashStore); ok && contentHash != "" {
		return digestHashAdapter{store: dh, contentHash: contentHash}
	}
	if ds, ok := s.store.(digest.Store); ok {
		return ds
	}
	return nil
}

func (s *Service) clipStoreFor(contentHash string) clip.Store {
	if ch, ok := s.store.(ClipHashStore); ok && contentHash != "" {
		return clipHashAdapter{store: ch, contentHash: contentHash}
	}
	if cs, ok := s.store.(clip.Store); ok {
		return cs
	}
	return nil
}

// recordMetadata extracts container tags once per content hash, resolves display names
// and slugs, and upserts the record into SQLite. Never fails the parent audio call.
func (s *Service) recordMetadata(ctx context.Context, resolved *source.Resolved, rawSource, contentHash string, durationS float64, podcastHint, episodeHint string) AudioMetadata {
	meta, _ := s.recordMetadataWithProbe(ctx, resolved, rawSource, contentHash, durationS, podcastHint, episodeHint)
	return meta
}

func (s *Service) recordMetadataWithProbe(ctx context.Context, resolved *source.Resolved, rawSource, contentHash string, durationS float64, podcastHint, episodeHint string) (AudioMetadata, *media.Probe) {
	start := time.Now()
	if resolved == nil || contentHash == "" {
		return AudioMetadata{}, nil
	}
	ms, hasStore := s.store.(MetadataStore)

	var existing AudioMetadata
	var found bool
	if hasStore && ms != nil {
		if got, ok, err := ms.GetMetadata(ctx, contentHash); err == nil && ok {
			existing = got
			found = true
		}
	}

	tags := media.Tags{
		Title:       existing.Title,
		Album:       existing.Album,
		Show:        existing.Show,
		Artist:      existing.Artist,
		AlbumArtist: existing.AlbumArtist,
	}
	var probe *media.Probe
	if !found || tags.Empty() {
		if s.clipMediaOps != nil {
			if read, err := s.clipMediaOps.ReadTags(ctx, resolved.Path); err == nil {
				tags = read
			}
		} else if p, read, err := media.ProbeWithTags(ctx, s.log, resolved.Path); err == nil {
			probe = p
			tags = read
		}
	}

	ep := clip.ResolveEpisodeNames(tags, rawSource, podcastHint, episodeHint)
	meta := AudioMetadata{
		ContentHash:     contentHash,
		DurationSeconds: durationS,
		Title:           tags.Title,
		Album:           tags.Album,
		Show:            tags.Show,
		Artist:          tags.Artist,
		AlbumArtist:     tags.AlbumArtist,
		PodcastName:     ep.PodcastName,
		EpisodeName:     ep.EpisodeName,
		PodcastSlug:     ep.PodcastSlug,
		EpisodeSlug:     ep.EpisodeSlug,
	}
	switch resolved.SourceKind {
	case "url":
		meta.SourceURL = strings.TrimSpace(rawSource)
	case "path":
		meta.SourcePath = resolved.Path
	}

	if found {
		if meta.SourceURL == "" {
			meta.SourceURL = existing.SourceURL
		}
		if meta.SourcePath == "" {
			meta.SourcePath = existing.SourcePath
		}
		if meta.DurationSeconds <= 0 {
			meta.DurationSeconds = existing.DurationSeconds
		}
		if meta.Title == "" {
			meta.Title = existing.Title
		}
		if meta.Album == "" {
			meta.Album = existing.Album
		}
		if meta.Show == "" {
			meta.Show = existing.Show
		}
		if meta.Artist == "" {
			meta.Artist = existing.Artist
		}
		if meta.AlbumArtist == "" {
			meta.AlbumArtist = existing.AlbumArtist
		}
		if existing.PodcastSlug != "" && existing.PodcastSlug != "podcast" && (meta.PodcastSlug == "" || meta.PodcastSlug == "podcast") {
			meta.PodcastName = existing.PodcastName
			meta.PodcastSlug = existing.PodcastSlug
		}
		if existing.EpisodeSlug != "" && existing.EpisodeSlug != "episode" && (meta.EpisodeSlug == "" || meta.EpisodeSlug == "episode") {
			meta.EpisodeName = existing.EpisodeName
			meta.EpisodeSlug = existing.EpisodeSlug
		}
	}

	if hasStore && ms != nil {
		if err := ms.UpsertMetadata(ctx, meta); err != nil {
			s.log.Warn("metadata upsert failed", "content_hash", logging.ShortHash(contentHash), "error_kind", errKind(err), "duration_ms", time.Since(start).Milliseconds(), "err", err)
		}
	}
	return meta, probe
}

type preparedSource struct {
	svc         *Service
	tool        string
	requestID   string
	contentHash string
	sourceHint  string
	podcastHint string
	episodeHint string
	meta        AudioMetadata

	mu       sync.Mutex
	resolved *source.Resolved
	probe    *media.Probe
}

func (p *preparedSource) CachedProbe() *media.Probe {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.probe
}

func (p *preparedSource) ImmediatePath() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.resolved != nil {
		return p.resolved.Path
	}
	return ""
}

func (p *preparedSource) HasResolved() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.resolved != nil
}

func (p *preparedSource) SourceInfo() (kind, host string, size int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.resolved != nil {
		return p.resolved.SourceKind, p.resolved.Host, p.resolved.Bytes
	}
	if p.meta.SourceURL != "" {
		return "url", "", 0
	}
	if p.meta.SourcePath != "" {
		return "path", "", 0
	}
	return "", "", 0
}

func (p *preparedSource) Cleanup() {
	p.mu.Lock()
	res := p.resolved
	p.resolved = nil
	p.mu.Unlock()
	if res != nil {
		res.Cleanup()
	}
}

func (p *preparedSource) EnsureAudio(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.resolved != nil {
		return p.resolved.Path, nil
	}
	chosen, kind, err := pickStoredSource(p.meta)
	if err != nil {
		return "", err
	}
	if kind == "url" {
		p.svc.log.Info(p.tool+" decision", "request_id", p.requestID, "stage", "retrieve", "kind", "url", "content_hash", logging.ShortHash(p.contentHash))
	}
	resolved, err := source.Resolve(ctx, chosen, source.Options{
		AudioRoot:        p.svc.cfg.AudioRoot,
		MaxFileSizeMB:    p.svc.cfg.MaxFileSizeMB,
		AllowPrivateURLs: p.svc.cfg.AllowPrivateURLs,
		Logger:           p.svc.log,
	})
	if err != nil {
		return "", err
	}
	actualHash := resolved.ContentHash
	if actualHash == "" {
		actualHash, err = hashFile(resolved.Path)
		if err != nil {
			resolved.Cleanup()
			return "", err
		}
	}
	// DAI guard: never reuse cached timestamps against audio whose bytes changed.
	if actualHash != p.meta.ContentHash {
		resolved.Cleanup()
		return "", fmt.Errorf("%w (expected=%s got=%s; likely dynamic ad insertion or modified file — re-run with source to re-index)", ErrContentChanged, logging.ShortHash(p.meta.ContentHash), logging.ShortHash(actualHash))
	}
	if strings.TrimSpace(p.podcastHint) != "" || strings.TrimSpace(p.episodeHint) != "" {
		var probe *media.Probe
		p.meta, probe = p.svc.recordMetadataWithProbe(ctx, resolved, chosen, p.meta.ContentHash, p.meta.DurationSeconds, p.podcastHint, p.episodeHint)
		if probe != nil {
			p.probe = probe
		}
	}
	p.resolved = resolved
	p.sourceHint = chosen
	return resolved.Path, nil
}

func (s *Service) prepareSource(ctx context.Context, tool, rawSource, wantHash, podcast, episode, requestID string) (*preparedSource, error) {
	rawSource = strings.TrimSpace(rawSource)
	wantHash = strings.TrimSpace(wantHash)
	if rawSource != "" && wantHash != "" {
		return nil, fmt.Errorf("%s: provide either source or content_hash, not both", tool)
	}
	if rawSource == "" && wantHash == "" {
		return nil, fmt.Errorf("%s: provide source or content_hash", tool)
	}

	if rawSource != "" {
		resolved, err := source.Resolve(ctx, rawSource, source.Options{
			AudioRoot:        s.cfg.AudioRoot,
			MaxFileSizeMB:    s.cfg.MaxFileSizeMB,
			AllowPrivateURLs: s.cfg.AllowPrivateURLs,
			Logger:           s.log,
		})
		if err != nil {
			return nil, err
		}
		contentHash := resolved.ContentHash
		if contentHash == "" {
			contentHash, err = hashFile(resolved.Path)
			if err != nil {
				resolved.Cleanup()
				return nil, err
			}
		}
		meta, probe := s.recordMetadataWithProbe(ctx, resolved, rawSource, contentHash, 0, podcast, episode)
		return &preparedSource{
			svc:         s,
			tool:        tool,
			requestID:   requestID,
			contentHash: contentHash,
			sourceHint:  rawSource,
			podcastHint: podcast,
			episodeHint: episode,
			meta:        meta,
			resolved:    resolved,
			probe:       probe,
		}, nil
	}

	ms, ok := s.store.(MetadataStore)
	if !ok || ms == nil {
		return nil, ErrMetadataDisabled
	}
	meta, found, err := ms.GetMetadata(ctx, wantHash)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: %s", ErrMetadataNotFound, wantHash)
	}
	sourceHint := meta.SourceURL
	if sourceHint == "" {
		sourceHint = meta.SourcePath
	}
	return &preparedSource{
		svc:         s,
		tool:        tool,
		requestID:   requestID,
		contentHash: meta.ContentHash,
		sourceHint:  sourceHint,
		podcastHint: podcast,
		episodeHint: episode,
		meta:        meta,
	}, nil
}

func pickStoredSource(meta AudioMetadata) (string, string, error) {
	if meta.SourcePath != "" {
		if _, err := os.Stat(meta.SourcePath); err == nil {
			return meta.SourcePath, "path", nil
		}
		// Local file is gone; fall back to stored URL if one exists, otherwise
		// let source.Resolve report ErrSourceNotFound with the missing path.
		if meta.SourceURL != "" {
			return meta.SourceURL, "url", nil
		}
		return meta.SourcePath, "path", nil
	}
	if meta.SourceURL != "" {
		return meta.SourceURL, "url", nil
	}
	return "", "", fmt.Errorf("%w: no stored source for %s", source.ErrSourceNotFound, meta.ContentHash)
}
