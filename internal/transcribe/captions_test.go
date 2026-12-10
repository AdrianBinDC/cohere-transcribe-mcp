package transcribe

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/config"
)

type wordMem struct {
	memStore
	words map[string][]captions.Word
}

func (w *wordMem) GetWords(_ context.Context, key string) ([]captions.Word, bool, error) {
	got, ok := w.words[key]
	return got, ok, nil
}

func (w *wordMem) PutWords(_ context.Context, key string, words []captions.Word) error {
	if w.words == nil {
		w.words = map[string][]captions.Word{}
	}
	w.words[key] = words
	return nil
}

func TestCaptionsCacheHitSkipsTimestampRequest(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = r.ParseMultipartForm(1 << 20)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"text": "Hello there.",
			"words": []map[string]any{
				{"word": "Hello", "start": 0.32, "end": 0.6},
				{"word": "there.", "start": 0.62, "end": 1.2},
			},
		})
	}))
	defer srv.Close()

	f := filepath.Join(t.TempDir(), "a.wav")
	if err := os.WriteFile(f, []byte("RIFF...."), 0o600); err != nil {
		t.Fatal(err)
	}
	db := &wordMem{}

	cfg := config.Config{
		BaseURL:       srv.URL,
		Model:         "cohere-nano",
		MaxInFlight:   2,
		HTTPTimeout:   time.Minute,
		MaxDurationS:  3900,
		MaxFileSizeMB: 700,
	}
	svc := New(cfg, slog.Default(), db)
	svc.client.HTTPClient = srv.Client()

	first, err := svc.Captions(context.Background(), Request{Source: f})
	if err != nil {
		t.Fatal(err)
	}
	if first.CacheHit || first.CueCount != 1 || first.SRT == "" || first.VTT == "" {
		t.Fatalf("first=%#v", first)
	}
	if issues := captions.LintSRT(first.SRT); len(issues) > 0 {
		t.Fatalf("srt lint: %v", issues)
	}
	if issues := captions.LintVTT(first.VTT); len(issues) > 0 {
		t.Fatalf("vtt lint: %v", issues)
	}
	second, err := svc.Captions(context.Background(), Request{Source: f})
	if err != nil {
		t.Fatal(err)
	}
	if !second.CacheHit {
		t.Fatalf("second=%#v", second)
	}
	if issues := captions.LintSRT(second.SRT); len(issues) > 0 {
		t.Fatalf("cached srt lint: %v", issues)
	}
	if issues := captions.LintVTT(second.VTT); len(issues) > 0 {
		t.Fatalf("cached vtt lint: %v", issues)
	}
	if calls.Load() != 1 {
		t.Fatalf("timestamp requests=%d", calls.Load())
	}
}

func TestTranscribeDoesNotRequestTimestamps(t *testing.T) {
	var sawFormat bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		sawFormat = r.FormValue("response_format") != ""
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "hi there", "duration": 2.0, "language": "en"})
	}))
	defer srv.Close()

	f := filepath.Join(t.TempDir(), "a.wav")
	if err := os.WriteFile(f, []byte("RIFF...."), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		BaseURL:       srv.URL,
		Model:         "cohere-nano",
		MaxInFlight:   2,
		HTTPTimeout:   time.Minute,
		MaxDurationS:  3900,
		MaxFileSizeMB: 700,
	}
	svc := New(cfg, slog.Default(), nil)
	svc.client.HTTPClient = srv.Client()
	out, err := svc.Run(context.Background(), Request{Source: f})
	if err != nil {
		t.Fatal(err)
	}
	if sawFormat {
		t.Fatal("transcribe requested timestamps")
	}
	if out.Text != "hi there" {
		t.Fatalf("text=%q", out.Text)
	}
}
