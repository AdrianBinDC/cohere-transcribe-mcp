package transcribe

import (
	"context"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/clip"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/digest"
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
