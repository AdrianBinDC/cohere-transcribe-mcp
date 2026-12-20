package cache

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/clip"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/transcribe"
)

// GetMetadata returns stored audio metadata for contentHash when present and fresh.
func (db *DB) GetMetadata(ctx context.Context, contentHash string) (transcribe.AudioMetadata, bool, error) {
	start := time.Now()
	m, ok, err := db.getMetadataImpl(ctx, contentHash)
	if err != nil {
		db.warnCacheOp("audio_metadata", "get", start, err)
	} else {
		db.debugCacheOp("audio_metadata", "get", start, &ok)
	}
	return m, ok, err
}

func (db *DB) getMetadataImpl(ctx context.Context, contentHash string) (transcribe.AudioMetadata, bool, error) {
	contentHash = strings.TrimSpace(contentHash)
	if contentHash == "" {
		return transcribe.AudioMetadata{}, false, nil
	}
	var m transcribe.AudioMetadata
	err := db.sql.QueryRowContext(ctx, `
SELECT content_hash, source_url, source_path, duration_seconds,
	title, album, show, artist, album_artist,
	podcast_name, episode_name, podcast_slug, episode_slug,
	created_at, updated_at
FROM audio_metadata WHERE content_hash = ?`, contentHash).Scan(
		&m.ContentHash, &m.SourceURL, &m.SourcePath, &m.DurationSeconds,
		&m.Title, &m.Album, &m.Show, &m.Artist, &m.AlbumArtist,
		&m.PodcastName, &m.EpisodeName, &m.PodcastSlug, &m.EpisodeSlug,
		&m.CreatedAt, &m.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return transcribe.AudioMetadata{}, false, nil
	}
	if err != nil {
		return transcribe.AudioMetadata{}, false, fmt.Errorf("cache: get metadata: %w", err)
	}
	if db.ttl > 0 && m.UpdatedAt < time.Now().Add(-db.ttl).Unix() {
		_, _ = db.sql.ExecContext(ctx, `DELETE FROM audio_metadata WHERE content_hash = ?`, contentHash)
		return transcribe.AudioMetadata{}, false, nil
	}
	return m, true, nil
}

// UpsertMetadata inserts or merges audio metadata for m.ContentHash without clobbering
// previously discovered URLs, tags, or non-generic podcast/episode names.
func (db *DB) UpsertMetadata(ctx context.Context, m transcribe.AudioMetadata) error {
	start := time.Now()
	err := db.upsertMetadataImpl(ctx, m)
	if err != nil {
		db.warnCacheOp("audio_metadata", "put", start, err)
	} else {
		db.debugCacheOp("audio_metadata", "put", start, nil)
	}
	return err
}

func (db *DB) upsertMetadataImpl(ctx context.Context, m transcribe.AudioMetadata) error {
	m.ContentHash = strings.TrimSpace(m.ContentHash)
	if m.ContentHash == "" {
		return fmt.Errorf("cache: upsert metadata: empty content_hash")
	}
	now := time.Now().Unix()

	existing, found, err := db.GetMetadata(ctx, m.ContentHash)
	if err != nil {
		return err
	}
	merged := mergeMetadata(existing, m, found, now)

	_, err = db.sql.ExecContext(ctx, `
INSERT INTO audio_metadata (
	content_hash, source_url, source_path, duration_seconds,
	title, album, show, artist, album_artist,
	podcast_name, episode_name, podcast_slug, episode_slug,
	created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(content_hash) DO UPDATE SET
	source_url=excluded.source_url,
	source_path=excluded.source_path,
	duration_seconds=excluded.duration_seconds,
	title=excluded.title,
	album=excluded.album,
	show=excluded.show,
	artist=excluded.artist,
	album_artist=excluded.album_artist,
	podcast_name=excluded.podcast_name,
	episode_name=excluded.episode_name,
	podcast_slug=excluded.podcast_slug,
	episode_slug=excluded.episode_slug,
	updated_at=excluded.updated_at
`, merged.ContentHash, merged.SourceURL, merged.SourcePath, merged.DurationSeconds,
		merged.Title, merged.Album, merged.Show, merged.Artist, merged.AlbumArtist,
		merged.PodcastName, merged.EpisodeName, merged.PodcastSlug, merged.EpisodeSlug,
		merged.CreatedAt, merged.UpdatedAt)
	if err != nil {
		return fmt.Errorf("cache: upsert metadata: %w", err)
	}
	db.maybePurgeExpired(ctx)
	return nil
}

func mergeMetadata(existing, incoming transcribe.AudioMetadata, found bool, now int64) transcribe.AudioMetadata {
	if !found {
		incoming.CreatedAt = now
		incoming.UpdatedAt = now
		return incoming
	}
	out := existing
	out.UpdatedAt = now
	if v := strings.TrimSpace(incoming.SourceURL); v != "" {
		out.SourceURL = v
	}
	if v := strings.TrimSpace(incoming.SourcePath); v != "" {
		out.SourcePath = v
	}
	if incoming.DurationSeconds > 0 {
		out.DurationSeconds = incoming.DurationSeconds
	}
	if v := strings.TrimSpace(incoming.Title); v != "" {
		out.Title = v
	}
	if v := strings.TrimSpace(incoming.Album); v != "" {
		out.Album = v
	}
	if v := strings.TrimSpace(incoming.Show); v != "" {
		out.Show = v
	}
	if v := strings.TrimSpace(incoming.Artist); v != "" {
		out.Artist = v
	}
	if v := strings.TrimSpace(incoming.AlbumArtist); v != "" {
		out.AlbumArtist = v
	}
	if shouldReplaceName(existing.PodcastSlug, incoming.PodcastSlug, "podcast") {
		out.PodcastName = strings.TrimSpace(incoming.PodcastName)
		out.PodcastSlug = strings.TrimSpace(incoming.PodcastSlug)
	}
	if shouldReplaceName(existing.EpisodeSlug, incoming.EpisodeSlug, "episode") {
		out.EpisodeName = strings.TrimSpace(incoming.EpisodeName)
		out.EpisodeSlug = strings.TrimSpace(incoming.EpisodeSlug)
	}
	return out
}

func shouldReplaceName(existingSlug, incomingSlug, generic string) bool {
	existingSlug = strings.TrimSpace(existingSlug)
	incomingSlug = strings.TrimSpace(incomingSlug)
	if incomingSlug == "" {
		return false
	}
	if existingSlug == "" || existingSlug == generic {
		return true
	}
	return incomingSlug != generic
}

// SearchMetadata returns fresh audio metadata records matching q, enriched with cache status.
func (db *DB) SearchMetadata(ctx context.Context, q transcribe.MetadataQuery) ([]transcribe.MetadataMatch, error) {
	start := time.Now()
	matches, err := db.searchMetadataImpl(ctx, q)
	if err != nil {
		db.warnCacheOp("audio_metadata", "search", start, err)
	} else {
		db.debugCacheOp("audio_metadata", "search", start, nil)
	}
	return matches, err
}

func (db *DB) searchMetadataImpl(ctx context.Context, q transcribe.MetadataQuery) ([]transcribe.MetadataMatch, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	var cutoff int64
	if db.ttl > 0 {
		cutoff = time.Now().Add(-db.ttl).Unix()
	}

	var args []any
	var b strings.Builder
	b.WriteString(`
SELECT m.content_hash, m.source_url, m.source_path, m.duration_seconds,
	m.title, m.album, m.show, m.artist, m.album_artist,
	m.podcast_name, m.episode_name, m.podcast_slug, m.episode_slug,
	m.created_at, m.updated_at,
	EXISTS(SELECT 1 FROM transcripts t WHERE t.content_hash = m.content_hash AND t.created_at >= ?) AS has_transcript,
	EXISTS(SELECT 1 FROM word_timestamps w WHERE w.content_hash = m.content_hash AND w.created_at >= ?) AS has_words,
	EXISTS(SELECT 1 FROM digests d WHERE d.content_hash = m.content_hash AND d.created_at >= ?) AS has_digest,
	(SELECT COUNT(*) FROM clips c WHERE c.content_hash = m.content_hash AND c.created_at >= ?) AS clip_count
FROM audio_metadata m
WHERE 1=1`)
	args = append(args, cutoff, cutoff, cutoff, cutoff)

	if db.ttl > 0 {
		b.WriteString(` AND m.updated_at >= ?`)
		args = append(args, cutoff)
	}
	if v := strings.TrimSpace(q.ContentHash); v != "" {
		b.WriteString(` AND m.content_hash = ?`)
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Source); v != "" {
		b.WriteString(` AND (m.source_url = ? OR m.source_path = ?)`)
		args = append(args, v, v)
	}
	if v := strings.TrimSpace(q.Podcast); v != "" {
		pat := "%" + strings.ToLower(v) + "%"
		slug := clip.Slugify(v, 0)
		slugPat := "%" + slug + "%"
		b.WriteString(` AND (LOWER(m.podcast_name) LIKE ? OR LOWER(m.podcast_slug) LIKE ? OR (? != '' AND m.podcast_slug LIKE ?))`)
		args = append(args, pat, pat, slug, slugPat)
	}
	if v := strings.TrimSpace(q.Episode); v != "" {
		pat := "%" + strings.ToLower(v) + "%"
		slug := clip.Slugify(v, 0)
		slugPat := "%" + slug + "%"
		b.WriteString(` AND (LOWER(m.episode_name) LIKE ? OR LOWER(m.episode_slug) LIKE ? OR (? != '' AND m.episode_slug LIKE ?))`)
		args = append(args, pat, pat, slug, slugPat)
	}
	if v := strings.TrimSpace(q.Query); v != "" {
		pat := "%" + strings.ToLower(v) + "%"
		b.WriteString(` AND (LOWER(m.podcast_name) LIKE ? OR LOWER(m.podcast_slug) LIKE ? OR LOWER(m.episode_name) LIKE ? OR LOWER(m.episode_slug) LIKE ? OR LOWER(m.title) LIKE ? OR LOWER(m.album) LIKE ? OR LOWER(m.show) LIKE ? OR LOWER(m.source_url) LIKE ? OR LOWER(m.source_path) LIKE ?)`)
		args = append(args, pat, pat, pat, pat, pat, pat, pat, pat, pat)
	}
	b.WriteString(` ORDER BY m.updated_at DESC LIMIT ?`)
	args = append(args, limit)

	rows, err := db.sql.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("cache: search metadata: %w", err)
	}
	defer func() { _ = rows.Close() }()

	matches := []transcribe.MetadataMatch{}
	for rows.Next() {
		var m transcribe.MetadataMatch
		var hasTranscript, hasWords, hasDigest int
		if err := rows.Scan(
			&m.ContentHash, &m.SourceURL, &m.SourcePath, &m.DurationSeconds,
			&m.Title, &m.Album, &m.Show, &m.Artist, &m.AlbumArtist,
			&m.PodcastName, &m.EpisodeName, &m.PodcastSlug, &m.EpisodeSlug,
			&m.CreatedAt, &m.UpdatedAt,
			&hasTranscript, &hasWords, &hasDigest, &m.ClipCount,
		); err != nil {
			return nil, fmt.Errorf("cache: scan metadata: %w", err)
		}
		m.HasTranscript = hasTranscript != 0
		m.HasWords = hasWords != 0
		m.HasDigest = hasDigest != 0
		matches = append(matches, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cache: rows metadata: %w", err)
	}
	return matches, nil
}
