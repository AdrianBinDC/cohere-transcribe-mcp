// Package cache is the SQLite adapter for transcribe.Store.
package cache

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/clip"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/digest"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/logging"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/transcribe"

	// Register the pure-Go SQLite driver with database/sql (no CGO).
	_ "modernc.org/sqlite"
)

// DB is a SQLite-backed transcript cache.
type DB struct {
	sql           *sql.DB
	ttl           time.Duration // 0 = no expiry
	log           *slog.Logger
	lastPurgeUnix atomic.Int64
}

func (db *DB) logger() *slog.Logger {
	if db == nil || db.log == nil {
		return slog.Default()
	}
	return db.log
}

func (db *DB) debugCacheOp(table, op string, start time.Time, hit *bool) {
	args := []any{"table", table, "op", op, "duration_ms", time.Since(start).Milliseconds()}
	if hit != nil {
		args = append(args, "hit", *hit)
	}
	db.logger().Debug("cache op", args...)
}

func (db *DB) warnCacheOp(table, op string, start time.Time, err error) {
	db.logger().Warn("cache op", "table", table, "op", op, "duration_ms", time.Since(start).Milliseconds(), "error_kind", logging.ErrKind(err))
}

func logPurgeCounts(log *slog.Logger, level slog.Level, counts map[string]int64, start time.Time) {
	get := func(k string) int64 { return counts[k] }
	log.Log(context.Background(), level, "cache purge",
		"purged_transcripts", get("transcripts"),
		"purged_word_timestamps", get("word_timestamps"),
		"purged_digests", get("digests"),
		"purged_clips", get("clips"),
		"purged_audio_metadata", get("audio_metadata"),
		"duration_ms", time.Since(start).Milliseconds())
}

// Open creates or opens a WAL SQLite database at path.
func Open(path string, ttl time.Duration, log *slog.Logger) (*DB, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("cache: path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("cache: mkdir: %w", err)
	}
	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("cache: open: %w", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if _, err := sqlDB.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("cache: wal: %w", err)
	}
	if _, err := sqlDB.Exec(`PRAGMA synchronous=NORMAL`); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("cache: synchronous: %w", err)
	}
	if _, err := sqlDB.Exec(`PRAGMA busy_timeout=5000`); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("cache: busy_timeout: %w", err)
	}
	const schema = `
CREATE TABLE IF NOT EXISTS transcripts (
	cache_key TEXT PRIMARY KEY,
	source TEXT NOT NULL DEFAULT '',
	content_hash TEXT NOT NULL,
	text TEXT NOT NULL,
	duration_seconds REAL NOT NULL DEFAULT 0,
	language TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	chunks INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_transcripts_created_at ON transcripts(created_at);
CREATE INDEX IF NOT EXISTS idx_transcripts_content_hash ON transcripts(content_hash);
CREATE INDEX IF NOT EXISTS idx_transcripts_hash_created ON transcripts(content_hash, created_at);
CREATE TABLE IF NOT EXISTS word_timestamps (
	cache_key TEXT PRIMARY KEY,
	content_hash TEXT NOT NULL DEFAULT '',
	words_json TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_word_timestamps_created_at ON word_timestamps(created_at);
CREATE TABLE IF NOT EXISTS digests (
	cache_key TEXT PRIMARY KEY,
	content_hash TEXT NOT NULL DEFAULT '',
	full_summary TEXT NOT NULL DEFAULT '',
	abbreviated_summary TEXT NOT NULL DEFAULT '',
	keep_ranges_json TEXT NOT NULL DEFAULT '[]',
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_digests_created_at ON digests(created_at);
CREATE TABLE IF NOT EXISTS clips (
	cache_key TEXT PRIMARY KEY,
	content_hash TEXT NOT NULL DEFAULT '',
	start_seconds REAL NOT NULL DEFAULT 0,
	end_seconds REAL NOT NULL DEFAULT 0,
	clip_text TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT '',
	verified INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_clips_created_at ON clips(created_at);
CREATE TABLE IF NOT EXISTS audio_metadata (
	content_hash TEXT PRIMARY KEY,
	source_url TEXT NOT NULL DEFAULT '',
	source_path TEXT NOT NULL DEFAULT '',
	duration_seconds REAL NOT NULL DEFAULT 0,
	title TEXT NOT NULL DEFAULT '',
	album TEXT NOT NULL DEFAULT '',
	show TEXT NOT NULL DEFAULT '',
	artist TEXT NOT NULL DEFAULT '',
	album_artist TEXT NOT NULL DEFAULT '',
	podcast_name TEXT NOT NULL DEFAULT '',
	episode_name TEXT NOT NULL DEFAULT '',
	podcast_slug TEXT NOT NULL DEFAULT '',
	episode_slug TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audio_metadata_updated_at ON audio_metadata(updated_at);
CREATE INDEX IF NOT EXISTS idx_audio_metadata_source_url ON audio_metadata(source_url);
CREATE INDEX IF NOT EXISTS idx_audio_metadata_source_path ON audio_metadata(source_path);
CREATE INDEX IF NOT EXISTS idx_audio_metadata_podcast_slug ON audio_metadata(podcast_slug);
CREATE INDEX IF NOT EXISTS idx_audio_metadata_episode_slug ON audio_metadata(episode_slug);
`
	if _, err := sqlDB.Exec(schema); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("cache: schema: %w", err)
	}
	if err := migrateContentHashColumns(sqlDB); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("cache: migrate: %w", err)
	}
	db := &DB{sql: sqlDB, ttl: ttl, log: log}
	purgeStart := time.Now()
	counts, err := db.purgeExpired(context.Background())
	if err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("cache: purge: %w", err)
	}
	if ttl > 0 {
		logPurgeCounts(db.logger(), slog.LevelInfo, counts, purgeStart)
	}
	db.lastPurgeUnix.Store(time.Now().Unix())
	return db, nil
}

// migrateContentHashColumns idempotently adds content_hash + indexes to databases
// created before audio_metadata lookup existed.
func migrateContentHashColumns(sqlDB *sql.DB) error {
	if _, err := sqlDB.Exec(`CREATE INDEX IF NOT EXISTS idx_transcripts_hash_created ON transcripts(content_hash, created_at)`); err != nil {
		return fmt.Errorf("index transcripts hash_created: %w", err)
	}
	for _, table := range []string{"word_timestamps", "digests", "clips"} {
		if err := ensureColumn(sqlDB, table, "content_hash", "TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
		idx := fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%s_content_hash ON %s(content_hash)", table, table)
		if _, err := sqlDB.Exec(idx); err != nil {
			return fmt.Errorf("index %s: %w", table, err)
		}
		covIdx := fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%s_hash_created ON %s(content_hash, created_at)", table, table)
		if _, err := sqlDB.Exec(covIdx); err != nil {
			return fmt.Errorf("index %s hash_created: %w", table, err)
		}
	}
	return nil
}

func ensureColumn(sqlDB *sql.DB, table, col, decl string) error {
	rows, err := sqlDB.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return fmt.Errorf("pragma %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return err
		}
		if strings.EqualFold(name, col) {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = sqlDB.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, col, decl))
	return err
}

// Close releases the database handle.
func (db *DB) Close() error {
	if db == nil || db.sql == nil {
		return nil
	}
	return db.sql.Close()
}

const purgeIntervalSecs int64 = 3600

func (db *DB) maybePurgeExpired(ctx context.Context) {
	if db.ttl <= 0 {
		return
	}
	now := time.Now().Unix()
	last := db.lastPurgeUnix.Load()
	if now-last < purgeIntervalSecs {
		return
	}
	if !db.lastPurgeUnix.CompareAndSwap(last, now) {
		return
	}
	_ = db.PurgeExpired(ctx)
}

// PurgeExpired deletes rows older than the configured TTL. No-op when TTL is 0.
func (db *DB) PurgeExpired(ctx context.Context) error {
	start := time.Now()
	counts, err := db.purgeExpired(ctx)
	if err != nil {
		db.logger().Warn("cache purge", "duration_ms", time.Since(start).Milliseconds(), "error_kind", logging.ErrKind(err))
		return err
	}
	db.lastPurgeUnix.Store(time.Now().Unix())
	logPurgeCounts(db.logger(), slog.LevelDebug, counts, start)
	return nil
}

func (db *DB) purgeExpired(ctx context.Context) (map[string]int64, error) {
	if db.ttl <= 0 {
		return map[string]int64{}, nil
	}
	cutoff := time.Now().Add(-db.ttl).Unix()
	counts := map[string]int64{}
	queries := []struct {
		table string
		query string
	}{
		{"transcripts", `DELETE FROM transcripts WHERE created_at < ?`},
		{"word_timestamps", `DELETE FROM word_timestamps WHERE created_at < ?`},
		{"digests", `DELETE FROM digests WHERE created_at < ?`},
		{"clips", `DELETE FROM clips WHERE created_at < ?`},
		{"audio_metadata", `DELETE FROM audio_metadata WHERE updated_at < ?`},
	}
	for _, q := range queries {
		res, err := db.sql.ExecContext(ctx, q.query, cutoff)
		if err != nil {
			return nil, fmt.Errorf("cache: purge %s: %w", q.table, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("cache: purge %s rows affected: %w", q.table, err)
		}
		counts[q.table] = n
	}
	return counts, nil
}

// GetClip returns a cached clip record when present and fresh.
func (db *DB) GetClip(ctx context.Context, key string) (clip.Record, bool, error) {
	start := time.Now()
	rec, ok, err := db.getClipImpl(ctx, key)
	if err != nil {
		db.warnCacheOp("clips", "get", start, err)
	} else {
		db.debugCacheOp("clips", "get", start, &ok)
	}
	return rec, ok, err
}

func (db *DB) getClipImpl(ctx context.Context, key string) (clip.Record, bool, error) {
	var rec clip.Record
	var verified int
	var createdAt int64
	err := db.sql.QueryRowContext(ctx, `
SELECT start_seconds, end_seconds, clip_text, reason, verified, created_at
FROM clips WHERE cache_key = ?`, key).Scan(&rec.StartSeconds, &rec.EndSeconds, &rec.ClipText, &rec.Reason, &verified, &createdAt)
	if err == sql.ErrNoRows {
		return clip.Record{}, false, nil
	}
	if err != nil {
		return clip.Record{}, false, fmt.Errorf("cache: get clip: %w", err)
	}
	if db.ttl > 0 && createdAt < time.Now().Add(-db.ttl).Unix() {
		_, _ = db.sql.ExecContext(ctx, `DELETE FROM clips WHERE cache_key = ?`, key)
		return clip.Record{}, false, nil
	}
	rec.Verified = verified != 0
	if rec.EndSeconds <= rec.StartSeconds {
		return clip.Record{}, false, nil
	}
	return rec, true, nil
}

// PutClip stores clip boundaries and text. Raw audio is never stored.
func (db *DB) PutClip(ctx context.Context, key string, rec clip.Record) error {
	return db.PutClipWithHash(ctx, key, "", rec)
}

// PutClipWithHash stores clip boundaries and links the row to contentHash.
func (db *DB) PutClipWithHash(ctx context.Context, key, contentHash string, rec clip.Record) error {
	start := time.Now()
	err := db.putClipWithHashImpl(ctx, key, contentHash, rec)
	if err != nil {
		db.warnCacheOp("clips", "put", start, err)
	} else {
		db.debugCacheOp("clips", "put", start, nil)
	}
	return err
}

func (db *DB) putClipWithHashImpl(ctx context.Context, key, contentHash string, rec clip.Record) error {
	if strings.TrimSpace(key) == "" {
		return fmt.Errorf("cache: put clip: empty key")
	}
	verified := 0
	if rec.Verified {
		verified = 1
	}
	_, err := db.sql.ExecContext(ctx, `
INSERT INTO clips (cache_key, content_hash, start_seconds, end_seconds, clip_text, reason, verified, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(cache_key) DO UPDATE SET
	content_hash=CASE WHEN excluded.content_hash != '' THEN excluded.content_hash ELSE clips.content_hash END,
	start_seconds=excluded.start_seconds,
	end_seconds=excluded.end_seconds,
	clip_text=excluded.clip_text,
	reason=excluded.reason,
	verified=excluded.verified,
	created_at=excluded.created_at
`, key, strings.TrimSpace(contentHash), rec.StartSeconds, rec.EndSeconds, rec.ClipText, rec.Reason, verified, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("cache: put clip: %w", err)
	}
	db.maybePurgeExpired(ctx)
	return nil
}

// GetLatestDigestByHash returns the newest fresh complete digest record for contentHash.
func (db *DB) GetLatestDigestByHash(ctx context.Context, contentHash string) (string, digest.Record, bool, error) {
	start := time.Now()
	key, rec, ok, err := db.getLatestDigestByHashImpl(ctx, contentHash)
	if err != nil {
		db.warnCacheOp("digests", "get_latest_by_hash", start, err)
	} else {
		db.debugCacheOp("digests", "get_latest_by_hash", start, &ok)
	}
	return key, rec, ok, err
}

func (db *DB) getLatestDigestByHashImpl(ctx context.Context, contentHash string) (string, digest.Record, bool, error) {
	contentHash = strings.TrimSpace(contentHash)
	if contentHash == "" {
		return "", digest.Record{}, false, nil
	}
	var cutoff int64
	if db.ttl > 0 {
		cutoff = time.Now().Add(-db.ttl).Unix()
	}
	rows, err := db.sql.QueryContext(ctx, `
SELECT cache_key, full_summary, abbreviated_summary, keep_ranges_json, created_at
FROM digests
WHERE content_hash = ? AND created_at >= ?
ORDER BY created_at DESC`, contentHash, cutoff)
	if err != nil {
		return "", digest.Record{}, false, fmt.Errorf("cache: get latest digest by hash: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var key string
		var rec digest.Record
		var rangesRaw string
		var createdAt int64
		if err := rows.Scan(&key, &rec.FullSummary, &rec.AbbreviatedSummary, &rangesRaw, &createdAt); err != nil {
			return "", digest.Record{}, false, fmt.Errorf("cache: scan latest digest: %w", err)
		}
		if strings.TrimSpace(rangesRaw) != "" {
			if err := json.Unmarshal([]byte(rangesRaw), &rec.KeepRanges); err != nil {
				continue
			}
		}
		if rec.Complete() {
			return key, rec, true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", digest.Record{}, false, fmt.Errorf("cache: rows latest digest: %w", err)
	}
	return "", digest.Record{}, false, nil
}

// GetDigest returns cached digest JSON fields when present and fresh.
func (db *DB) GetDigest(ctx context.Context, key string) (digest.Record, bool, error) {
	start := time.Now()
	rec, ok, err := db.getDigestImpl(ctx, key)
	if err != nil {
		db.warnCacheOp("digests", "get", start, err)
	} else {
		db.debugCacheOp("digests", "get", start, &ok)
	}
	return rec, ok, err
}

func (db *DB) getDigestImpl(ctx context.Context, key string) (digest.Record, bool, error) {
	var rec digest.Record
	var rangesRaw string
	var createdAt int64
	err := db.sql.QueryRowContext(ctx, `
SELECT full_summary, abbreviated_summary, keep_ranges_json, created_at
FROM digests WHERE cache_key = ?`, key).Scan(&rec.FullSummary, &rec.AbbreviatedSummary, &rangesRaw, &createdAt)
	if err == sql.ErrNoRows {
		return digest.Record{}, false, nil
	}
	if err != nil {
		return digest.Record{}, false, fmt.Errorf("cache: get digest: %w", err)
	}
	if db.ttl > 0 && createdAt < time.Now().Add(-db.ttl).Unix() {
		_, _ = db.sql.ExecContext(ctx, `DELETE FROM digests WHERE cache_key = ?`, key)
		return digest.Record{}, false, nil
	}
	if strings.TrimSpace(rangesRaw) != "" {
		if err := json.Unmarshal([]byte(rangesRaw), &rec.KeepRanges); err != nil {
			return digest.Record{}, false, fmt.Errorf("cache: decode keep_ranges: %w", err)
		}
	}
	if strings.TrimSpace(rec.FullSummary) == "" && strings.TrimSpace(rec.AbbreviatedSummary) == "" && len(rec.KeepRanges) == 0 {
		return digest.Record{}, false, nil
	}
	return rec, true, nil
}

// PutDigest stores digest summaries and keep ranges as JSON. Raw audio is never stored.
func (db *DB) PutDigest(ctx context.Context, key string, rec digest.Record) error {
	return db.PutDigestWithHash(ctx, key, "", rec)
}

// PutDigestWithHash stores digest summaries and links the row to contentHash.
func (db *DB) PutDigestWithHash(ctx context.Context, key, contentHash string, rec digest.Record) error {
	start := time.Now()
	err := db.putDigestWithHashImpl(ctx, key, contentHash, rec)
	if err != nil {
		db.warnCacheOp("digests", "put", start, err)
	} else {
		db.debugCacheOp("digests", "put", start, nil)
	}
	return err
}

func (db *DB) putDigestWithHashImpl(ctx context.Context, key, contentHash string, rec digest.Record) error {
	if strings.TrimSpace(key) == "" {
		return fmt.Errorf("cache: put digest: empty key")
	}
	rangesRaw, err := json.Marshal(rec.KeepRanges)
	if err != nil {
		return fmt.Errorf("cache: encode keep_ranges: %w", err)
	}
	_, err = db.sql.ExecContext(ctx, `
INSERT INTO digests (cache_key, content_hash, full_summary, abbreviated_summary, keep_ranges_json, created_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(cache_key) DO UPDATE SET
	content_hash=CASE WHEN excluded.content_hash != '' THEN excluded.content_hash ELSE digests.content_hash END,
	full_summary=excluded.full_summary,
	abbreviated_summary=excluded.abbreviated_summary,
	keep_ranges_json=excluded.keep_ranges_json,
	created_at=excluded.created_at
`, key, strings.TrimSpace(contentHash), rec.FullSummary, rec.AbbreviatedSummary, string(rangesRaw), time.Now().Unix())
	if err != nil {
		return fmt.Errorf("cache: put digest: %w", err)
	}
	db.maybePurgeExpired(ctx)
	return nil
}

// GetWords returns cached word timestamps when present and fresh.
func (db *DB) GetWords(ctx context.Context, key string) ([]captions.Word, bool, error) {
	start := time.Now()
	words, ok, err := db.getWordsImpl(ctx, key)
	if err != nil {
		db.warnCacheOp("word_timestamps", "get", start, err)
	} else {
		db.debugCacheOp("word_timestamps", "get", start, &ok)
	}
	return words, ok, err
}

func (db *DB) getWordsImpl(ctx context.Context, key string) ([]captions.Word, bool, error) {
	var raw string
	var createdAt int64
	err := db.sql.QueryRowContext(ctx, `SELECT words_json, created_at FROM word_timestamps WHERE cache_key = ?`, key).Scan(&raw, &createdAt)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("cache: get words: %w", err)
	}
	if db.ttl > 0 && createdAt < time.Now().Add(-db.ttl).Unix() {
		_, _ = db.sql.ExecContext(ctx, `DELETE FROM word_timestamps WHERE cache_key = ?`, key)
		return nil, false, nil
	}
	var words []captions.Word
	if err := json.Unmarshal([]byte(raw), &words); err != nil {
		return nil, false, fmt.Errorf("cache: decode words: %w", err)
	}
	if len(words) == 0 {
		return nil, false, nil
	}
	return words, true, nil
}

// PutWords stores word timestamps as JSON. Audio bytes are not stored.
func (db *DB) PutWords(ctx context.Context, key string, words []captions.Word) error {
	return db.PutWordsWithHash(ctx, key, "", words)
}

// PutWordsWithHash stores word timestamps and links the row to contentHash.
func (db *DB) PutWordsWithHash(ctx context.Context, key, contentHash string, words []captions.Word) error {
	start := time.Now()
	err := db.putWordsWithHashImpl(ctx, key, contentHash, words)
	if err != nil {
		db.warnCacheOp("word_timestamps", "put", start, err)
	} else {
		db.debugCacheOp("word_timestamps", "put", start, nil)
	}
	return err
}

func (db *DB) putWordsWithHashImpl(ctx context.Context, key, contentHash string, words []captions.Word) error {
	if strings.TrimSpace(key) == "" {
		return fmt.Errorf("cache: put words: empty key")
	}
	raw, err := json.Marshal(words)
	if err != nil {
		return fmt.Errorf("cache: encode words: %w", err)
	}
	_, err = db.sql.ExecContext(ctx, `
INSERT INTO word_timestamps (cache_key, content_hash, words_json, created_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(cache_key) DO UPDATE SET
	content_hash=CASE WHEN excluded.content_hash != '' THEN excluded.content_hash ELSE word_timestamps.content_hash END,
	words_json=excluded.words_json,
	created_at=excluded.created_at
`, key, strings.TrimSpace(contentHash), string(raw), time.Now().Unix())
	if err != nil {
		return fmt.Errorf("cache: put words: %w", err)
	}
	db.maybePurgeExpired(ctx)
	return nil
}

// Get implements transcribe.Store.
func (db *DB) Get(ctx context.Context, key string) (transcribe.Entry, bool, error) {
	start := time.Now()
	e, ok, err := db.getImpl(ctx, key)
	if err != nil {
		db.warnCacheOp("transcripts", "get", start, err)
	} else {
		db.debugCacheOp("transcripts", "get", start, &ok)
	}
	return e, ok, err
}

func (db *DB) getImpl(ctx context.Context, key string) (transcribe.Entry, bool, error) {
	var e transcribe.Entry
	var createdAt int64
	err := db.sql.QueryRowContext(ctx, `
SELECT cache_key, source, content_hash, text, duration_seconds, language, model, chunks, created_at
FROM transcripts WHERE cache_key = ?`, key).Scan(
		&e.Key, &e.Source, &e.ContentHash, &e.Text, &e.DurationSeconds, &e.Language, &e.Model, &e.Chunks, &createdAt,
	)
	if err == sql.ErrNoRows {
		return transcribe.Entry{}, false, nil
	}
	if err != nil {
		return transcribe.Entry{}, false, fmt.Errorf("cache: get: %w", err)
	}
	if strings.TrimSpace(e.Text) == "" {
		_, _ = db.sql.ExecContext(ctx, `DELETE FROM transcripts WHERE cache_key = ?`, key)
		return transcribe.Entry{}, false, nil
	}
	if db.ttl > 0 && createdAt < time.Now().Add(-db.ttl).Unix() {
		_, _ = db.sql.ExecContext(ctx, `DELETE FROM transcripts WHERE cache_key = ?`, key)
		return transcribe.Entry{}, false, nil
	}
	return e, true, nil
}

// Put implements transcribe.Store.
func (db *DB) Put(ctx context.Context, e transcribe.Entry) error {
	start := time.Now()
	err := db.putImpl(ctx, e)
	if err != nil {
		db.warnCacheOp("transcripts", "put", start, err)
	} else {
		db.debugCacheOp("transcripts", "put", start, nil)
	}
	return err
}

func (db *DB) putImpl(ctx context.Context, e transcribe.Entry) error {
	if strings.TrimSpace(e.Key) == "" {
		return fmt.Errorf("cache: put: empty key")
	}
	if strings.TrimSpace(e.Text) == "" {
		return fmt.Errorf("cache: put: empty text")
	}
	_, err := db.sql.ExecContext(ctx, `
INSERT INTO transcripts (
	cache_key, source, content_hash, text, duration_seconds, language, model, chunks, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(cache_key) DO UPDATE SET
	source=excluded.source,
	content_hash=excluded.content_hash,
	text=excluded.text,
	duration_seconds=excluded.duration_seconds,
	language=excluded.language,
	model=excluded.model,
	chunks=excluded.chunks,
	created_at=excluded.created_at
`, e.Key, e.Source, e.ContentHash, e.Text, e.DurationSeconds, e.Language, e.Model, e.Chunks, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("cache: put: %w", err)
	}
	// TTL purge is throttled and best-effort; a failed purge must not fail a successful write.
	db.maybePurgeExpired(ctx)
	return nil
}
