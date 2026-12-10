package cache

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/transcribe"
)

func TestPutGetRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "c.db"), 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	e := transcribe.Entry{
		Key:             "k1",
		Source:          "https://example.com/a.mp3",
		ContentHash:     "abc",
		Text:            "hello world",
		DurationSeconds: 12.5,
		Language:        "en",
		Model:           "cohere-nano",
		Chunks:          1,
	}
	if err := db.Put(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	got, ok, err := db.Get(context.Background(), "k1")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if got.Text != e.Text || got.Model != e.Model || got.Chunks != 1 {
		t.Fatalf("%+v", got)
	}
}

func TestExpiredIsMissAndDeleted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	db, err := Open(path, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	e := transcribe.Entry{Key: "old", ContentHash: "h", Text: "stale", Model: "m"}
	if err := db.Put(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	// Backdate created_at beyond TTL.
	if _, err := db.sql.Exec(`UPDATE transcripts SET created_at = ? WHERE cache_key = ?`, time.Now().Add(-2*time.Hour).Unix(), "old"); err != nil {
		t.Fatal(err)
	}
	_, ok, err := db.Get(context.Background(), "old")
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("expected miss for expired row")
	}
	var n int
	if err := db.sql.QueryRow(`SELECT COUNT(*) FROM transcripts WHERE cache_key = ?`, "old").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("expired row not deleted, n=%d", n)
	}
}

func TestEmptyTextIsMiss(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "c.db"), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.sql.Exec(`INSERT INTO transcripts (cache_key, content_hash, text, created_at) VALUES ('e','h','',?)`, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	_, ok, err := db.Get(context.Background(), "e")
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}
