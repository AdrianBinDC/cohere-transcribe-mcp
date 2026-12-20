package cache

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/clip"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/digest"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/transcribe"
)

func TestMigrateLegacySchemaAddsContentHashColumns(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	legacy := `
CREATE TABLE transcripts (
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
CREATE TABLE word_timestamps (
	cache_key TEXT PRIMARY KEY,
	words_json TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE TABLE digests (
	cache_key TEXT PRIMARY KEY,
	full_summary TEXT NOT NULL DEFAULT '',
	abbreviated_summary TEXT NOT NULL DEFAULT '',
	keep_ranges_json TEXT NOT NULL DEFAULT '[]',
	created_at INTEGER NOT NULL
);
CREATE TABLE clips (
	cache_key TEXT PRIMARY KEY,
	start_seconds REAL NOT NULL DEFAULT 0,
	end_seconds REAL NOT NULL DEFAULT 0,
	clip_text TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT '',
	verified INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
INSERT INTO word_timestamps (cache_key, words_json, created_at) VALUES ('wk1', '[{"word":"hi","start":0,"end":0.5}]', 4102444800);
`
	if _, err := raw.Exec(legacy); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	db, err := Open(dbPath, 30*24*time.Hour, nil)
	if err != nil {
		t.Fatalf("Open legacy db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Existing rows survive migration.
	words, ok, err := db.GetWords(context.Background(), "wk1")
	if err != nil || !ok || len(words) != 1 {
		t.Fatalf("legacy words lost: ok=%v err=%v words=%#v", ok, err, words)
	}

	// New hash-linked writes work immediately.
	if err := db.PutWordsWithHash(context.Background(), "wk2", "hash-1", []captions.Word{{Word: "test", Start: 0, End: 1}}); err != nil {
		t.Fatal(err)
	}
}

func TestUpsertMetadataMergesWithoutClobbering(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "c.db"), 30*24*time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	// First write: URL with generic fallback podcast name.
	if err := db.UpsertMetadata(ctx, transcribe.AudioMetadata{
		ContentHash:     "hash-a",
		SourceURL:       "https://example.com/episode-42.mp3",
		DurationSeconds: 1800,
		PodcastName:     "podcast",
		EpisodeName:     "episode-42",
		PodcastSlug:     "podcast",
		EpisodeSlug:     "episode-42",
	}); err != nil {
		t.Fatal(err)
	}

	// Second write: local file + caller hint upgrades podcast name without losing SourceURL.
	if err := db.UpsertMetadata(ctx, transcribe.AudioMetadata{
		ContentHash: "hash-a",
		SourcePath:  "/audio/episode-42.mp3",
		Album:       "Example Podcast",
		Title:       "Episode 42",
		PodcastName: "Example Podcast",
		EpisodeName: "Episode 42",
		PodcastSlug: "example-podcast",
		EpisodeSlug: "episode-42",
	}); err != nil {
		t.Fatal(err)
	}

	// Third write: bare fallback must not downgrade real podcast name back to "podcast".
	if err := db.UpsertMetadata(ctx, transcribe.AudioMetadata{
		ContentHash: "hash-a",
		PodcastName: "podcast",
		EpisodeName: "episode",
		PodcastSlug: "podcast",
		EpisodeSlug: "episode",
	}); err != nil {
		t.Fatal(err)
	}

	got, ok, err := db.GetMetadata(ctx, "hash-a")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if got.SourceURL != "https://example.com/episode-42.mp3" || got.SourcePath != "/audio/episode-42.mp3" {
		t.Fatalf("sources=%q / %q", got.SourceURL, got.SourcePath)
	}
	if got.PodcastSlug != "example-podcast" || got.EpisodeSlug != "episode-42" || got.DurationSeconds != 1800 {
		t.Fatalf("merged=%+v", got)
	}
}

func TestSearchMetadataJoinsCacheStatusAndRespectsTTL(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "c.db"), time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	if err := db.UpsertMetadata(ctx, transcribe.AudioMetadata{
		ContentHash:     "hash-42",
		SourceURL:       "https://example.com/episode-42.mp3",
		DurationSeconds: 600,
		PodcastName:     "Example Podcast",
		EpisodeName:     "Episode 42",
		PodcastSlug:     "example-podcast",
		EpisodeSlug:     "episode-42",
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Put(ctx, transcribe.Entry{
		Key:         "tk-42",
		Source:      "https://example.com/episode-42.mp3",
		ContentHash: "hash-42",
		Text:        "hello world",
		Model:       "cohere-nano",
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.PutWordsWithHash(ctx, "tk-42", "hash-42", []captions.Word{{Word: "hello", Start: 0, End: 0.5}}); err != nil {
		t.Fatal(err)
	}
	if err := db.PutDigestWithHash(ctx, "dk-42", "hash-42", digest.Record{FullSummary: "summary"}); err != nil {
		t.Fatal(err)
	}
	if err := db.PutClipWithHash(ctx, "ck-42", "hash-42", clip.Record{StartSeconds: 1, EndSeconds: 3, ClipText: "hello"}); err != nil {
		t.Fatal(err)
	}

	matches, err := db.SearchMetadata(ctx, transcribe.MetadataQuery{Podcast: "example"})
	if err != nil || len(matches) != 1 {
		t.Fatalf("matches=%d err=%v", len(matches), err)
	}
	m := matches[0]
	if !m.HasTranscript || !m.HasWords || !m.HasDigest || m.ClipCount != 1 {
		t.Fatalf("cache status=%+v", m)
	}

	// Exact source lookup works too.
	bySrc, err := db.SearchMetadata(ctx, transcribe.MetadataQuery{Source: "https://example.com/episode-42.mp3"})
	if err != nil || len(bySrc) != 1 || bySrc[0].ContentHash != "hash-42" {
		t.Fatalf("bySrc=%#v err=%v", bySrc, err)
	}

	// Expire metadata by backdating updated_at.
	if _, err := db.sql.Exec(`UPDATE audio_metadata SET updated_at = ? WHERE content_hash = ?`, time.Now().Add(-2*time.Hour).Unix(), "hash-42"); err != nil {
		t.Fatal(err)
	}
	expired, err := db.SearchMetadata(ctx, transcribe.MetadataQuery{ContentHash: "hash-42"})
	if err != nil || len(expired) != 0 {
		t.Fatalf("expected expired row omitted, got %#v err=%v", expired, err)
	}
}

func TestSearchMetadataSlugMatchesPunctuationVariants(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "c.db"), time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	if err := db.UpsertMetadata(ctx, transcribe.AudioMetadata{
		ContentHash: "hash-punc",
		SourceURL:   "https://example.com/ep42.mp3",
		PodcastName: "Example`s Podcast",
		EpisodeName: "Episode 42: Speaker’s Update",
		PodcastSlug: clip.Slugify("Example`s Podcast", 0),
		EpisodeSlug: clip.Slugify("Episode 42: Speaker’s Update", 0),
	}); err != nil {
		t.Fatal(err)
	}

	// Straight apostrophe query must match backtick and curly-apostrophe stored names via slug matching.
	matches, err := db.SearchMetadata(ctx, transcribe.MetadataQuery{
		Podcast: "Example's Podcast",
		Episode: "Speaker's Update",
	})
	if err != nil || len(matches) != 1 || matches[0].ContentHash != "hash-punc" {
		t.Fatalf("expected 1 punctuation-variant match, got matches=%+v err=%v", matches, err)
	}
}

func TestCompositeCoveringIndexesExist(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "c.db"), time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	want := []string{
		"idx_transcripts_hash_created",
		"idx_word_timestamps_hash_created",
		"idx_digests_hash_created",
		"idx_clips_hash_created",
	}
	for _, idx := range want {
		var name string
		err := db.sql.QueryRow(`SELECT name FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&name)
		if err != nil || name != idx {
			t.Fatalf("missing composite index %s: name=%q err=%v", idx, name, err)
		}
	}
}

func TestGetLatestDigestByHash(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "c.db"), time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	// Incomplete digest must be ignored.
	if err := db.PutDigestWithHash(ctx, "dk-incomplete", "hash-d", digest.Record{
		FullSummary: "Only full summary",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := db.GetLatestDigestByHash(ctx, "hash-d"); err != nil || ok {
		t.Fatalf("expected incomplete digest ignored, got ok=%v err=%v", ok, err)
	}

	// Older complete digest and newer complete digest.
	older := digest.Record{
		FullSummary:        "Older full.",
		AbbreviatedSummary: "Older short.",
		KeepRanges:         []digest.KeepRange{{Start: 0, End: 2}},
	}
	newer := digest.Record{
		FullSummary:        "Newer full.",
		AbbreviatedSummary: "Newer short.",
		KeepRanges:         []digest.KeepRange{{Start: 1, End: 4}},
	}
	if err := db.PutDigestWithHash(ctx, "dk-old", "hash-d", older); err != nil {
		t.Fatal(err)
	}
	if err := db.PutDigestWithHash(ctx, "dk-new", "hash-d", newer); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	if _, err := db.sql.Exec(`UPDATE digests SET created_at = ? WHERE cache_key = 'dk-old'`, now-10); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.Exec(`UPDATE digests SET created_at = ? WHERE cache_key = 'dk-new'`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.Exec(`UPDATE digests SET created_at = ? WHERE cache_key = 'dk-incomplete'`, now+10); err != nil {
		t.Fatal(err)
	}

	key, rec, ok, err := db.GetLatestDigestByHash(ctx, "hash-d")
	if err != nil || !ok || key != "dk-new" || rec.FullSummary != "Newer full." {
		t.Fatalf("got key=%q ok=%v rec=%+v err=%v", key, ok, rec, err)
	}

	// Expire both complete digests -> miss.
	if _, err := db.sql.Exec(`UPDATE digests SET created_at = ? WHERE cache_key IN ('dk-old', 'dk-new')`, now-7200); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := db.GetLatestDigestByHash(ctx, "hash-d"); err != nil || ok {
		t.Fatalf("expected expired digests ignored, got ok=%v err=%v", ok, err)
	}
}
