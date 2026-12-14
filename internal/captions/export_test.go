package captions

import (
	"context"
	"testing"
)

type memCache struct {
	words map[string][]Word
}

func (m *memCache) GetWords(_ context.Context, key string) ([]Word, bool, error) {
	w, ok := m.words[key]
	return w, ok, nil
}

func (m *memCache) PutWords(_ context.Context, key string, words []Word) error {
	if m.words == nil {
		m.words = map[string][]Word{}
	}
	m.words[key] = words
	return nil
}

type countingSource struct {
	calls int
	words []Word
}

func (c *countingSource) Words(context.Context, string, string, string, string) ([]Word, error) {
	c.calls++
	return c.words, nil
}

func TestExportReusesCachedWords(t *testing.T) {
	cache := &memCache{words: map[string][]Word{
		"abc": {
			{Word: "Hello", Start: 0.32, End: 0.6},
			{Word: "there.", Start: 0.62, End: 1.2},
		},
	}}
	src := &countingSource{words: []Word{{Word: "nope.", Start: 0, End: 1}}}
	got, err := Export(context.Background(), ExportRequest{
		Path:        "unused.wav",
		ContentHash: "hash-abc",
		Key:         "abc",
		Model:       "cohere-nano",
		Cache:       cache,
		From:        src,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.ContentHash != "hash-abc" {
		t.Fatalf("content_hash=%q", got.ContentHash)
	}
	if src.calls != 0 {
		t.Fatalf("timestamp requests=%d", src.calls)
	}
	if !got.CacheHit || got.CueCount != 1 {
		t.Fatalf("result=%#v", got)
	}
	if got.SRT == "" || got.VTT == "" {
		t.Fatalf("missing captions: %#v", got)
	}
	if issues := LintSRT(got.SRT); len(issues) > 0 {
		t.Fatalf("srt lint: %v", issues)
	}
	if issues := LintVTT(got.VTT); len(issues) > 0 {
		t.Fatalf("vtt lint: %v", issues)
	}
}

func TestExportStoresWordsOnMiss(t *testing.T) {
	cache := &memCache{}
	src := &countingSource{words: []Word{
		{Word: "Hello", Start: 0.32, End: 0.6},
		{Word: "there.", Start: 0.62, End: 1.2},
	}}
	got, err := Export(context.Background(), ExportRequest{
		Path:  "clip.wav",
		Key:   "miss",
		Model: "cohere-nano",
		Cache: cache,
		From:  src,
	})
	if err != nil {
		t.Fatal(err)
	}
	if src.calls != 1 || got.CacheHit {
		t.Fatalf("calls=%d hit=%v", src.calls, got.CacheHit)
	}
	if len(cache.words["miss"]) != 2 {
		t.Fatalf("stored=%#v", cache.words["miss"])
	}
	if issues := LintSRT(got.SRT); len(issues) > 0 {
		t.Fatalf("srt lint: %v", issues)
	}
	if issues := LintVTT(got.VTT); len(issues) > 0 {
		t.Fatalf("vtt lint: %v", issues)
	}
}
