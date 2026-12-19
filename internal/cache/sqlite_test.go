package cache

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/transcribe"
)

func TestPutGetRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "c.db"), 30*24*time.Hour, nil)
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
	db, err := Open(path, time.Hour, nil)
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
	db, err := Open(filepath.Join(t.TempDir(), "c.db"), 0, nil)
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

func TestCacheOpsLogTimingAndPurgeOnOpen(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	db, err := Open(filepath.Join(t.TempDir(), "c.db"), 30*24*time.Hour, log)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if !strings.Contains(buf.String(), `"msg":"cache purge"`) || !strings.Contains(buf.String(), `"level":"INFO"`) {
		t.Fatalf("expected Info cache purge on open, got %s", buf.String())
	}
	buf.Reset()
	if err := db.Put(context.Background(), transcribe.Entry{Key: "k1", Text: "hello", ContentHash: "abc", DurationSeconds: 1}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := db.Get(context.Background(), "k1"); err != nil || !ok {
		t.Fatalf("get ok=%v err=%v", ok, err)
	}
	if _, ok, err := db.Get(context.Background(), "missing"); err != nil || ok {
		t.Fatalf("miss ok=%v err=%v", ok, err)
	}
	out := buf.String()
	if !strings.Contains(out, `"msg":"cache op"`) || !strings.Contains(out, `"table":"transcripts"`) || !strings.Contains(out, `"duration_ms"`) {
		t.Fatalf("expected cache op records, got %s", out)
	}
	if !strings.Contains(out, `"hit":true`) || !strings.Contains(out, `"hit":false`) {
		t.Fatalf("expected hit true/false records, got %s", out)
	}
	if strings.Contains(out, "hello") {
		t.Fatalf("log leaked payload: %s", out)
	}
}
