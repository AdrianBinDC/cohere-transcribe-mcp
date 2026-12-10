package transcribe

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/config"
)

type memStore struct {
	mu      sync.Mutex
	entries map[string]Entry
	getErr  error
	putErr  error
	gets    int
	puts    int
}

func (m *memStore) Get(_ context.Context, key string) (Entry, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gets++
	if m.getErr != nil {
		return Entry{}, false, m.getErr
	}
	e, ok := m.entries[key]
	return e, ok, nil
}

func (m *memStore) Put(_ context.Context, e Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.puts++
	if m.putErr != nil {
		return m.putErr
	}
	if m.entries == nil {
		m.entries = map[string]Entry{}
	}
	m.entries[e.Key] = e
	return nil
}

func TestRunHappyPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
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
	if out.Text != "hi there" || out.Model != "cohere-nano" {
		t.Fatalf("%+v", out)
	}
}

func TestTranscribeFilesParallel(t *testing.T) {
	var inflight atomic.Int32
	var peak atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inflight.Add(1)
		defer inflight.Add(-1)
		for {
			old := peak.Load()
			if n <= old || peak.CompareAndSwap(old, n) {
				break
			}
		}
		time.Sleep(80 * time.Millisecond)
		_ = r.ParseMultipartForm(1 << 20)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "chunk", "duration": 1.0})
	}))
	defer srv.Close()

	dir := t.TempDir()
	files := make([]string, 4)
	for i := range files {
		p := filepath.Join(dir, "part-"+strconv.Itoa(i)+".wav")
		if err := os.WriteFile(p, []byte("RIFF"), 0o600); err != nil {
			t.Fatal(err)
		}
		files[i] = p
	}

	cfg := config.Config{
		BaseURL:     srv.URL,
		Model:       "cohere-nano",
		MaxInFlight: 4,
		HTTPTimeout: time.Minute,
	}
	svc := New(cfg, slog.Default(), nil)
	svc.client.HTTPClient = srv.Client()

	start := time.Now()
	outs, err := svc.transcribeFiles(context.Background(), files, Request{}, "cohere-nano", "test")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if len(outs) != 4 {
		t.Fatalf("outs=%d", len(outs))
	}
	if peak.Load() < 2 {
		t.Fatalf("expected parallel upstream calls, peak=%d", peak.Load())
	}
	// Serial would be ~320ms; parallel should be well under that.
	if elapsed > 250*time.Millisecond {
		t.Fatalf("too slow for parallel chunks: %v (peak=%d)", elapsed, peak.Load())
	}
}

func TestRunCacheHitMissAndFallback(t *testing.T) {
	var upstreamHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		_ = r.ParseMultipartForm(1 << 20)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "cached later", "duration": 3.0, "language": "en"})
	}))
	defer srv.Close()

	f := filepath.Join(t.TempDir(), "a.wav")
	if err := os.WriteFile(f, []byte("RIFF-cache-bytes"), 0o600); err != nil {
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
	store := &memStore{entries: map[string]Entry{}}
	svc := New(cfg, slog.Default(), store)
	svc.client.HTTPClient = srv.Client()

	out, err := svc.Run(context.Background(), Request{Source: f})
	if err != nil {
		t.Fatal(err)
	}
	if out.CacheHit || out.Text != "cached later" {
		t.Fatalf("miss: %+v", out)
	}
	if upstreamHits.Load() != 1 || store.puts != 1 {
		t.Fatalf("upstream=%d puts=%d", upstreamHits.Load(), store.puts)
	}

	out2, err := svc.Run(context.Background(), Request{Source: f})
	if err != nil {
		t.Fatal(err)
	}
	if !out2.CacheHit || out2.Text != "cached later" {
		t.Fatalf("hit: %+v", out2)
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("expected no second upstream, got %d", upstreamHits.Load())
	}

	// Different model → miss.
	out3, err := svc.Run(context.Background(), Request{Source: f, Model: "cohere"})
	if err != nil {
		t.Fatal(err)
	}
	if out3.CacheHit {
		t.Fatal("expected miss for different model")
	}
	if upstreamHits.Load() != 2 {
		t.Fatalf("upstream=%d", upstreamHits.Load())
	}

	// Store get error → live path.
	store.getErr = errors.New("db down")
	out4, err := svc.Run(context.Background(), Request{Source: f})
	if err != nil {
		t.Fatal(err)
	}
	if out4.CacheHit {
		t.Fatal("expected fallthrough on get error")
	}
	if upstreamHits.Load() != 3 {
		t.Fatalf("upstream=%d", upstreamHits.Load())
	}
}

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
