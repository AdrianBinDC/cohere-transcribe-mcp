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
