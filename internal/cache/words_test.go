package cache

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
)

func TestWordCacheRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "c.db"), 30*24*time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	words := []captions.Word{{Word: "Hello", Start: 0.32, End: 0.6}}
	if err := db.PutWords(context.Background(), "words-1", words); err != nil {
		t.Fatal(err)
	}
	got, ok, err := db.GetWords(context.Background(), "words-1")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if len(got) != 1 || got[0].Word != "Hello" || got[0].Start != 0.32 {
		t.Fatalf("%#v", got)
	}
}
