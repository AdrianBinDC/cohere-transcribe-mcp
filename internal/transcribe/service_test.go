package transcribe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/config"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/digest"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/media"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/summarizer"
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

	var progressMsgs []string
	var progressMu sync.Mutex
	start := time.Now()
	outs, _, err := svc.transcribeFiles(context.Background(), files, Request{
		OnProgress: func(done, total float64, message string) {
			progressMu.Lock()
			progressMsgs = append(progressMsgs, message)
			progressMu.Unlock()
			if total != 4 {
				t.Errorf("progress total=%v want 4", total)
			}
			if done < 1 || done > 4 {
				t.Errorf("progress done=%v out of range", done)
			}
		},
	}, "cohere-nano", "test")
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
	progressMu.Lock()
	defer progressMu.Unlock()
	if len(progressMsgs) != 4 {
		t.Fatalf("progress events=%d want 4: %#v", len(progressMsgs), progressMsgs)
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

type fullMemStore struct {
	wordMem
	digests map[string]digest.Record
}

func (f *fullMemStore) GetDigest(_ context.Context, key string) (digest.Record, bool, error) {
	rec, ok := f.digests[key]
	return rec, ok, nil
}

func (f *fullMemStore) PutDigest(_ context.Context, key string, rec digest.Record) error {
	if f.digests == nil {
		f.digests = map[string]digest.Record{}
	}
	f.digests[key] = rec
	return nil
}

type stubMediaOps struct {
	cutCalls int
	now      func() time.Time
}

func (s *stubMediaOps) Probe(_ context.Context, path string) (*media.Probe, error) {
	if filepath.Ext(path) == ".mp3" {
		return &media.Probe{DurationS: 2.0}, nil
	}
	return &media.Probe{DurationS: 10.0}, nil
}

func (s *stubMediaOps) DetectSilence(_ context.Context, _ string) ([]media.Span, error) {
	return nil, nil
}

func (s *stubMediaOps) CutAndJoinMP3(_ context.Context, _ string, _ []media.Span, destPath string) error {
	s.cutCalls++
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(destPath, []byte("ID3-short"), 0o600); err != nil {
		return err
	}
	if s.now != nil {
		ts := s.now()
		_ = os.Chtimes(destPath, ts, ts)
	}
	return nil
}

func TestTranscribeDoesNotCallSummarizer(t *testing.T) {
	var sumCalls atomic.Int32
	sumSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sumCalls.Add(1)
		http.Error(w, "summarizer must not be called", http.StatusInternalServerError)
	}))
	defer sumSrv.Close()

	asrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "Example Podcast Episode 42.", "duration": 5.0, "language": "en"})
	}))
	defer asrSrv.Close()

	f := filepath.Join(t.TempDir(), "ep42.wav")
	if err := os.WriteFile(f, []byte("RIFF-ep42"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		BaseURL:               asrSrv.URL,
		Model:                 "cohere-nano",
		MaxInFlight:           2,
		HTTPTimeout:           time.Minute,
		MaxDurationS:          3900,
		MaxFileSizeMB:         700,
		SummarizerBaseURL:     sumSrv.URL,
		SummarizerModel:       "local-llm",
		DigestAudioDir:        t.TempDir(),
		DigestAudioTTLMinutes: 30,
	}
	svc := New(cfg, slog.Default(), &fullMemStore{})
	svc.client.HTTPClient = asrSrv.Client()

	out, err := svc.Run(context.Background(), Request{Source: f})
	if err != nil {
		t.Fatal(err)
	}
	if out.Text != "Example Podcast Episode 42." {
		t.Fatalf("text=%q", out.Text)
	}
	if sumCalls.Load() != 0 {
		t.Fatalf("transcribe called summarizer %d times", sumCalls.Load())
	}
}

func TestDigestEndToEndCacheReuseAndMP3Expiry(t *testing.T) {
	var asrCalls, sumCalls atomic.Int32
	asrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asrCalls.Add(1)
		_ = r.ParseMultipartForm(1 << 20)
		if r.FormValue("response_format") != "verbose_json" {
			t.Errorf("expected verbose_json on digest ASR call")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"text":     "Welcome to Example Podcast. Sponsor read here. Main claim with key detail.",
			"duration": 10.0,
			"language": "en",
			"words": []map[string]any{
				{"word": "Welcome", "start": 0.0, "end": 0.4},
				{"word": "to", "start": 0.45, "end": 0.6},
				{"word": "Example", "start": 0.65, "end": 1.0},
				{"word": "Podcast.", "start": 1.05, "end": 1.5},
				{"word": "Sponsor", "start": 2.0, "end": 2.5},
				{"word": "read", "start": 2.6, "end": 3.0},
				{"word": "here.", "start": 3.1, "end": 3.6},
				{"word": "Main", "start": 5.0, "end": 5.4},
				{"word": "claim", "start": 5.5, "end": 6.0},
				{"word": "with", "start": 6.1, "end": 6.4},
				{"word": "key", "start": 6.5, "end": 6.8},
				{"word": "detail.", "start": 6.9, "end": 7.5},
			},
		})
	}))
	defer asrSrv.Close()

	sumSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := sumCalls.Add(1)
		var content string
		switch n {
		case 1:
			content = "Full summary of Episode 42."
		case 2:
			content = `[{"first": 2, "last": 2, "reason": "Main claim and key detail."}]`
		default:
			content = "Abbreviated summary of kept claims."
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": content}},
			},
		})
	}))
	defer sumSrv.Close()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	f := filepath.Join(t.TempDir(), "ep42.wav")
	if err := os.WriteFile(f, []byte("RIFF-digest-42"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := &fullMemStore{}
	cfg := config.Config{
		BaseURL:               asrSrv.URL,
		Model:                 "cohere-nano",
		MaxInFlight:           2,
		HTTPTimeout:           time.Minute,
		MaxDurationS:          3900,
		MaxFileSizeMB:         700,
		SummarizerBaseURL:     sumSrv.URL,
		SummarizerModel:       "local-llm",
		DigestAudioDir:        filepath.Join(t.TempDir(), "digest"),
		DigestAudioTTLMinutes: 30,
	}
	svc := New(cfg, slog.Default(), store)
	svc.client.HTTPClient = asrSrv.Client()
	svc.summarizer = &summarizer.Client{BaseURL: sumSrv.URL, Model: "local-llm", HTTPClient: sumSrv.Client()}
	svc.audioStore.Now = clock
	stubMedia := &stubMediaOps{now: clock}
	svc.mediaOps = stubMedia

	first, err := svc.Digest(context.Background(), DigestRequest{Source: f})
	if err != nil {
		t.Fatalf("first digest: %v", err)
	}
	if first.FullSummary != "Full summary of Episode 42." || first.AbbreviatedSummary != "Abbreviated summary of kept claims." {
		t.Fatalf("first=%+v", first)
	}
	if asrCalls.Load() != 1 || sumCalls.Load() != 3 || stubMedia.cutCalls != 1 {
		t.Fatalf("cold counts: asr=%d sum=%d cut=%d", asrCalls.Load(), sumCalls.Load(), stubMedia.cutCalls)
	}

	// Plain transcribe reuses cached transcript without touching ASR or summarizer.
	tr, err := svc.Run(context.Background(), Request{Source: f})
	if err != nil {
		t.Fatal(err)
	}
	if !tr.CacheHit || asrCalls.Load() != 1 || sumCalls.Load() != 3 {
		t.Fatalf("expected transcribe cache hit: tr=%+v asr=%d sum=%d", tr, asrCalls.Load(), sumCalls.Load())
	}

	// Second digest within 30 minutes hits both JSON and MP3 caches.
	now = now.Add(5 * time.Minute)
	second, err := svc.Digest(context.Background(), DigestRequest{Source: f})
	if err != nil {
		t.Fatalf("second digest: %v", err)
	}
	if !second.CacheHits.Audio || !second.CacheHits.FullSummary || asrCalls.Load() != 1 || sumCalls.Load() != 3 || stubMedia.cutCalls != 1 {
		t.Fatalf("second=%+v asr=%d sum=%d cut=%d", second, asrCalls.Load(), sumCalls.Load(), stubMedia.cutCalls)
	}

	// After 31 minutes, MP3 expires and is rebuilt from cached keep ranges with zero ASR/summarizer calls.
	now = now.Add(26 * time.Minute)
	third, err := svc.Digest(context.Background(), DigestRequest{Source: f})
	if err != nil {
		t.Fatalf("third digest: %v", err)
	}
	if third.CacheHits.Audio || !third.CacheHits.KeepRanges || !third.CacheHits.FullSummary || !third.CacheHits.AbbreviatedSummary {
		t.Fatalf("third=%+v", third)
	}
	if asrCalls.Load() != 1 || sumCalls.Load() != 3 || stubMedia.cutCalls != 2 {
		t.Fatalf("rebuild counts: asr=%d sum=%d cut=%d", asrCalls.Load(), sumCalls.Load(), stubMedia.cutCalls)
	}
}

func TestVerboseFilesParallel(t *testing.T) {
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
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, fh, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		idxStr := strings.TrimSuffix(strings.TrimPrefix(fh.Filename, "part-"), ".wav")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"text":     "chunk-" + idxStr,
			"duration": 10.0,
			"language": "en",
			"words": []map[string]any{
				{"word": "w" + idxStr, "start": 1.0, "end": 2.0},
			},
		})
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

	var progressMsgs []string
	var progressMu sync.Mutex
	start := time.Now()
	res, _, err := svc.verboseFiles(context.Background(), files, "cohere-nano", "", "", nil, func(done, total float64, message string) {
		progressMu.Lock()
		progressMsgs = append(progressMsgs, message)
		progressMu.Unlock()
		if total != 4 {
			t.Errorf("progress total=%v want 4", total)
		}
		if done < 1 || done > 4 {
			t.Errorf("progress done=%v out of range", done)
		}
	}, "")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if peak.Load() < 2 || peak.Load() > 4 {
		t.Fatalf("peak=%d want [2,4]", peak.Load())
	}
	if elapsed > 250*time.Millisecond {
		t.Fatalf("too slow for parallel chunks: %v (peak=%d)", elapsed, peak.Load())
	}
	if res.Text != "chunk-0 chunk-1 chunk-2 chunk-3" {
		t.Fatalf("text=%q", res.Text)
	}
	if len(res.Words) != 4 {
		t.Fatalf("words=%d want 4", len(res.Words))
	}
	for i, w := range res.Words {
		wantWord := fmt.Sprintf("w%d", i)
		wantStart := float64(i)*10.0 + 1.0
		wantEnd := float64(i)*10.0 + 2.0
		if w.Word != wantWord || math.Abs(w.Start-wantStart) > 1e-6 || math.Abs(w.End-wantEnd) > 1e-6 {
			t.Fatalf("word[%d]=%+v want %s [%.1f, %.1f]", i, w, wantWord, wantStart, wantEnd)
		}
	}
	if svc.inflight.Load() != 0 {
		t.Fatalf("inflight=%d want 0", svc.inflight.Load())
	}
	progressMu.Lock()
	defer progressMu.Unlock()
	if len(progressMsgs) != 4 {
		t.Fatalf("progress events=%d want 4: %#v", len(progressMsgs), progressMsgs)
	}
}

func TestVerboseFilesEnforcesSemaphore(t *testing.T) {
	var inflight atomic.Int32
	var peak atomic.Int32
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		n := inflight.Add(1)
		defer inflight.Add(-1)
		for {
			old := peak.Load()
			if n <= old || peak.CompareAndSwap(old, n) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		_ = r.ParseMultipartForm(1 << 20)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"text":     "ok",
			"duration": 1.0,
			"words":    []map[string]any{{"word": "ok", "start": 0.1, "end": 0.5}},
		})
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
		MaxInFlight: 2,
		HTTPTimeout: time.Minute,
	}
	svc := New(cfg, slog.Default(), nil)
	svc.client.HTTPClient = srv.Client()

	if _, _, err := svc.verboseFiles(context.Background(), files, "cohere-nano", "", "", nil, nil, ""); err != nil {
		t.Fatal(err)
	}
	if peak.Load() > 2 || peak.Load() < 1 {
		t.Fatalf("peak=%d want [1,2]", peak.Load())
	}
	if svc.inflight.Load() != 0 {
		t.Fatalf("inflight=%d want 0", svc.inflight.Load())
	}

	// Single-file call must also respect pre-filled s.sem.
	hitsBefore := hits.Load()
	svc1 := New(config.Config{
		BaseURL:     srv.URL,
		Model:       "cohere-nano",
		MaxInFlight: 1,
		HTTPTimeout: time.Minute,
	}, slog.Default(), nil)
	svc1.client.HTTPClient = srv.Client()
	svc1.sem <- struct{}{}

	done := make(chan error, 1)
	go func() {
		_, _, err := svc1.verboseFiles(context.Background(), files[:1], "cohere-nano", "", "", nil, nil, "")
		done <- err
	}()

	time.Sleep(60 * time.Millisecond)
	if hits.Load() != hitsBefore {
		t.Fatalf("expected single-file call to block on s.sem, got hits=%d before=%d", hits.Load(), hitsBefore)
	}
	<-svc1.sem
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if hits.Load() != hitsBefore+1 {
		t.Fatalf("expected upstream hit after releasing s.sem, got hits=%d before=%d", hits.Load(), hitsBefore)
	}
	if svc1.inflight.Load() != 0 {
		t.Fatalf("svc1 inflight=%d want 0", svc1.inflight.Load())
	}
}

func TestVerboseFilesCancel(t *testing.T) {
	t.Run("caller_cancel", func(t *testing.T) {
		release := make(chan struct{})
		started := make(chan struct{}, 4)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			started <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-release:
			}
			http.Error(w, "canceled", http.StatusRequestTimeout)
		}))
		defer srv.Close()
		defer close(release)

		dir := t.TempDir()
		files := make([]string, 4)
		for i := range files {
			p := filepath.Join(dir, "part-"+strconv.Itoa(i)+".wav")
			if err := os.WriteFile(p, []byte("RIFF"), 0o600); err != nil {
				t.Fatal(err)
			}
			files[i] = p
		}

		svc := New(config.Config{
			BaseURL:     srv.URL,
			Model:       "cohere-nano",
			MaxInFlight: 2,
			HTTPTimeout: time.Minute,
		}, slog.Default(), nil)
		svc.client.HTTPClient = srv.Client()

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, _, err := svc.verboseFiles(ctx, files, "cohere-nano", "", "", nil, nil, "")
			done <- err
		}()

		<-started
		cancel()

		select {
		case err := <-done:
			if err == nil {
				t.Fatal("expected error on cancel")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("verboseFiles did not return promptly after cancel")
		}
		if svc.inflight.Load() != 0 {
			t.Fatalf("inflight=%d want 0", svc.inflight.Load())
		}
	})

	t.Run("chunk_failure_cancels_siblings", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseMultipartForm(1 << 20)
			_, fh, err := r.FormFile("file")
			if err == nil && fh.Filename == "part-0.wav" {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			select {
			case <-r.Context().Done():
			case <-release:
			}
			http.Error(w, "canceled", http.StatusRequestTimeout)
		}))
		defer srv.Close()
		defer close(release)

		dir := t.TempDir()
		files := make([]string, 4)
		for i := range files {
			p := filepath.Join(dir, "part-"+strconv.Itoa(i)+".wav")
			if err := os.WriteFile(p, []byte("RIFF"), 0o600); err != nil {
				t.Fatal(err)
			}
			files[i] = p
		}

		svc := New(config.Config{
			BaseURL:     srv.URL,
			Model:       "cohere-nano",
			MaxInFlight: 4,
			HTTPTimeout: time.Minute,
		}, slog.Default(), nil)
		svc.client.HTTPClient = srv.Client()

		start := time.Now()
		_, _, err := svc.verboseFiles(context.Background(), files, "cohere-nano", "", "", nil, nil, "")
		if err == nil {
			t.Fatal("expected error when chunk fails")
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("took too long to cancel siblings: %v", time.Since(start))
		}
		if svc.inflight.Load() != 0 {
			t.Fatalf("inflight=%d want 0", svc.inflight.Load())
		}
	})
}

func TestContentHashReturnedAndReusedWithoutHTTP(t *testing.T) {
	var audioHits atomic.Int32
	audioSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		audioHits.Add(1)
		_, _ = w.Write([]byte("RIFF-episode-42-bytes"))
	}))
	defer audioSrv.Close()

	var asrCalls atomic.Int32
	asrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asrCalls.Add(1)
		_ = r.ParseMultipartForm(1 << 20)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"text":     "Welcome back. Battery costs fell again.",
			"duration": 10.0,
			"language": "en",
			"words": []map[string]any{
				{"word": "Welcome", "start": 0.0, "end": 0.4},
				{"word": "back.", "start": 0.5, "end": 1.0},
				{"word": "Battery", "start": 5.0, "end": 5.5},
				{"word": "costs", "start": 5.6, "end": 6.0},
				{"word": "fell", "start": 6.1, "end": 6.4},
				{"word": "again.", "start": 6.5, "end": 7.0},
			},
		})
	}))
	defer asrSrv.Close()

	var sumCalls atomic.Int32
	sumSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := sumCalls.Add(1)
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		content := "Full summary of Episode 42."
		if n == 2 || (len(body.Messages) > 1 && strings.Contains(body.Messages[1].Content, "Numbered sentences")) {
			content = `{"keep":[{"first":1,"last":1,"reason":"Main claim."}]}`
		} else if n >= 3 {
			content = "Abbreviated summary of kept claims."
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": content}}},
		})
	}))
	defer sumSrv.Close()

	store := newMemMetaStore()
	cfg := config.Config{
		BaseURL:               asrSrv.URL,
		Model:                 "cohere-nano",
		MaxInFlight:           2,
		HTTPTimeout:           time.Minute,
		MaxDurationS:          3900,
		MaxFileSizeMB:         700,
		SummarizerBaseURL:     sumSrv.URL,
		SummarizerModel:       "local-llm",
		DigestAudioDir:        filepath.Join(t.TempDir(), "audio"),
		DigestAudioTTLMinutes: 30,
		AllowPrivateURLs:      true,
	}
	svc := New(cfg, slog.Default(), store)
	svc.client.HTTPClient = asrSrv.Client()
	svc.summarizer = &summarizer.Client{BaseURL: sumSrv.URL, Model: "local-llm", HTTPClient: sumSrv.Client()}
	svc.mediaOps = &stubMediaOps{}
	svc.clipMediaOps = &stubClipMedia{}

	ctx := context.Background()
	audioURL := audioSrv.URL + "/episode-42.mp3"

	// 1. transcribe: cold by URL, warm by content_hash -> 0 extra HTTP requests.
	tr1, err := svc.Run(ctx, Request{Source: audioURL})
	if err != nil {
		t.Fatalf("Run cold: %v", err)
	}
	if tr1.ContentHash == "" || audioHits.Load() != 1 {
		t.Fatalf("tr1=%+v audioHits=%d", tr1, audioHits.Load())
	}
	hash := tr1.ContentHash
	tr2, err := svc.Run(ctx, Request{ContentHash: hash})
	if err != nil {
		t.Fatalf("Run by hash: %v", err)
	}
	if !tr2.CacheHit || tr2.ContentHash != hash || audioHits.Load() != 1 {
		t.Fatalf("tr2=%+v audioHits=%d", tr2, audioHits.Load())
	}

	// 2. captions: cold by URL, warm by content_hash -> 0 extra HTTP requests.
	cap1, err := svc.Captions(ctx, Request{Source: audioURL})
	if err != nil {
		t.Fatalf("Captions cold: %v", err)
	}
	if cap1.ContentHash != hash || audioHits.Load() != 2 {
		t.Fatalf("cap1=%+v audioHits=%d", cap1, audioHits.Load())
	}
	cap2, err := svc.Captions(ctx, Request{ContentHash: hash})
	if err != nil {
		t.Fatalf("Captions by hash: %v", err)
	}
	if !cap2.CacheHit || cap2.ContentHash != hash || audioHits.Load() != 2 {
		t.Fatalf("cap2=%+v audioHits=%d", cap2, audioHits.Load())
	}

	// 3. digest: cold by URL, warm by content_hash -> 0 extra HTTP requests.
	dig1, err := svc.Digest(ctx, DigestRequest{Source: audioURL})
	if err != nil {
		t.Fatalf("Digest cold: %v", err)
	}
	if dig1.ContentHash != hash || audioHits.Load() != 3 {
		t.Fatalf("dig1=%+v audioHits=%d", dig1, audioHits.Load())
	}
	dig2, err := svc.Digest(ctx, DigestRequest{ContentHash: hash})
	if err != nil {
		t.Fatalf("Digest by hash: %v", err)
	}
	if !dig2.CacheHits.FullSummary || !dig2.CacheHits.KeepRanges || !dig2.CacheHits.AbbreviatedSummary || !dig2.CacheHits.Audio {
		t.Fatalf("expected full digest cache hits: %+v", dig2.CacheHits)
	}
	if dig2.ContentHash != hash || audioHits.Load() != 3 {
		t.Fatalf("dig2=%+v audioHits=%d", dig2, audioHits.Load())
	}

	// 4. clip: cold by URL, warm by content_hash -> 0 extra HTTP requests.
	start, end := 1.0, 4.0
	cl1, err := svc.Clip(ctx, ClipRequest{Source: audioURL, StartSeconds: &start, EndSeconds: &end, SnapToSilence: false})
	if err != nil {
		t.Fatalf("Clip cold: %v", err)
	}
	if cl1.ContentHash != hash || audioHits.Load() != 4 {
		t.Fatalf("cl1=%+v audioHits=%d", cl1, audioHits.Load())
	}
	cl2, err := svc.Clip(ctx, ClipRequest{ContentHash: hash, StartSeconds: &start, EndSeconds: &end, SnapToSilence: false})
	if err != nil {
		t.Fatalf("Clip by hash: %v", err)
	}
	if !cl2.CacheHits.Clip || !cl2.CacheHits.Audio || cl2.ContentHash != hash || audioHits.Load() != 4 {
		t.Fatalf("cl2=%+v audioHits=%d", cl2, audioHits.Load())
	}
}

func TestDigestByContentHashExpiredMP3RebuildsAndDetectsDAI(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	var audioHits atomic.Int32
	var body atomic.Value
	body.Store([]byte("RIFF-digest-v1"))
	audioSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		audioHits.Add(1)
		_, _ = w.Write(body.Load().([]byte))
	}))
	defer audioSrv.Close()

	var asrCalls atomic.Int32
	asrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asrCalls.Add(1)
		_ = r.ParseMultipartForm(1 << 20)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"text":     "Welcome back. Battery costs fell again.",
			"duration": 10.0,
			"language": "en",
			"words": []map[string]any{
				{"word": "Welcome", "start": 0.0, "end": 0.4},
				{"word": "back.", "start": 0.5, "end": 1.0},
				{"word": "Battery", "start": 5.0, "end": 5.5},
				{"word": "costs", "start": 5.6, "end": 6.0},
				{"word": "fell", "start": 6.1, "end": 6.4},
				{"word": "again.", "start": 6.5, "end": 7.0},
			},
		})
	}))
	defer asrSrv.Close()

	var sumCalls atomic.Int32
	sumSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := sumCalls.Add(1)
		content := "Full summary of Episode 42."
		if n == 2 {
			content = `{"keep":[{"first":1,"last":1,"reason":"Main claim."}]}`
		} else if n >= 3 {
			content = "Abbreviated summary of kept claims."
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": content}}},
		})
	}))
	defer sumSrv.Close()

	store := newMemMetaStore()
	cfg := config.Config{
		BaseURL:               asrSrv.URL,
		Model:                 "cohere-nano",
		MaxInFlight:           2,
		HTTPTimeout:           time.Minute,
		MaxDurationS:          3900,
		MaxFileSizeMB:         700,
		SummarizerBaseURL:     sumSrv.URL,
		SummarizerModel:       "local-llm",
		DigestAudioDir:        filepath.Join(t.TempDir(), "digest"),
		DigestAudioTTLMinutes: 30,
		AllowPrivateURLs:      true,
	}
	svc := New(cfg, slog.Default(), store)
	svc.client.HTTPClient = asrSrv.Client()
	svc.summarizer = &summarizer.Client{BaseURL: sumSrv.URL, Model: "local-llm", HTTPClient: sumSrv.Client()}
	svc.audioStore.Now = clock
	stubMedia := &stubMediaOps{now: clock}
	svc.mediaOps = stubMedia

	ctx := context.Background()
	first, err := svc.Digest(ctx, DigestRequest{Source: audioSrv.URL + "/ep.mp3"})
	if err != nil {
		t.Fatalf("first digest: %v", err)
	}
	hash := first.ContentHash
	if hash == "" || audioHits.Load() != 1 || asrCalls.Load() != 1 || sumCalls.Load() != 3 || stubMedia.cutCalls != 1 {
		t.Fatalf("cold state mismatch: hash=%q hits=%d asr=%d sum=%d cut=%d", hash, audioHits.Load(), asrCalls.Load(), sumCalls.Load(), stubMedia.cutCalls)
	}

	// Expire MP3: re-downloads once, rebuilds MP3 only (0 ASR, 0 LLM).
	now = now.Add(31 * time.Minute)
	rebuilt, err := svc.Digest(ctx, DigestRequest{ContentHash: hash})
	if err != nil {
		t.Fatalf("rebuild digest: %v", err)
	}
	if rebuilt.CacheHits.Audio || !rebuilt.CacheHits.FullSummary || !rebuilt.CacheHits.KeepRanges || !rebuilt.CacheHits.AbbreviatedSummary {
		t.Fatalf("unexpected rebuild cache hits: %+v", rebuilt.CacheHits)
	}
	if audioHits.Load() != 2 || asrCalls.Load() != 1 || sumCalls.Load() != 3 || stubMedia.cutCalls != 2 {
		t.Fatalf("rebuild counts: hits=%d asr=%d sum=%d cut=%d", audioHits.Load(), asrCalls.Load(), sumCalls.Load(), stubMedia.cutCalls)
	}

	// Expire MP3 again and change bytes at source URL -> DAI guard fails with ErrContentChanged, no cut.
	now = now.Add(31 * time.Minute)
	body.Store([]byte("RIFF-digest-v2-dai"))
	_, err = svc.Digest(ctx, DigestRequest{ContentHash: hash})
	if !errors.Is(err, ErrContentChanged) {
		t.Fatalf("expected ErrContentChanged, got %v", err)
	}
	if stubMedia.cutCalls != 2 {
		t.Fatalf("expected no cut on DAI mismatch, cutCalls=%d", stubMedia.cutCalls)
	}
}

func TestSourceAndContentHashMutualExclusivity(t *testing.T) {
	svc := New(config.Config{
		Model:          "cohere-nano",
		MaxInFlight:    1,
		DigestAudioDir: t.TempDir(),
	}, slog.Default(), newMemMetaStore())
	ctx := context.Background()
	start, end := 1.0, 2.0

	if _, err := svc.Run(ctx, Request{}); err == nil {
		t.Fatal("Run with neither source nor content_hash should fail")
	}
	if _, err := svc.Run(ctx, Request{Source: "a.mp3", ContentHash: "abc"}); err == nil {
		t.Fatal("Run with both source and content_hash should fail")
	}
	if _, err := svc.Captions(ctx, Request{}); err == nil {
		t.Fatal("Captions with neither source nor content_hash should fail")
	}
	if _, err := svc.Captions(ctx, Request{Source: "a.mp3", ContentHash: "abc"}); err == nil {
		t.Fatal("Captions with both source and content_hash should fail")
	}
	if _, err := svc.Digest(ctx, DigestRequest{}); err == nil {
		t.Fatal("Digest with neither source nor content_hash should fail")
	}
	if _, err := svc.Digest(ctx, DigestRequest{Source: "a.mp3", ContentHash: "abc"}); err == nil {
		t.Fatal("Digest with both source and content_hash should fail")
	}
	if _, err := svc.Clip(ctx, ClipRequest{StartSeconds: &start, EndSeconds: &end}); err == nil {
		t.Fatal("Clip with neither source nor content_hash should fail")
	}
	if _, err := svc.Clip(ctx, ClipRequest{Source: "a.mp3", ContentHash: "abc", StartSeconds: &start, EndSeconds: &end}); err == nil {
		t.Fatal("Clip with both source and content_hash should fail")
	}
}

func TestCaptionsEmitsProgressOnMiss(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

	svc := New(config.Config{
		BaseURL:       srv.URL,
		Model:         "cohere-nano",
		MaxInFlight:   2,
		HTTPTimeout:   time.Minute,
		MaxDurationS:  3900,
		MaxFileSizeMB: 700,
	}, slog.Default(), &wordMem{})
	svc.client.HTTPClient = srv.Client()

	var mu sync.Mutex
	var msgs []string
	_, err := svc.Captions(context.Background(), Request{
		Source: f,
		OnProgress: func(_, _ float64, message string) {
			mu.Lock()
			msgs = append(msgs, message)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		"resolving audio source",
		"transcribing 1 chunk(s)",
		"transcribed chunk 1/1",
		"formatting captions",
	}
	mu.Lock()
	defer mu.Unlock()
	if len(msgs) != len(want) {
		t.Fatalf("msgs=%#v want=%#v", msgs, want)
	}
	for i := range want {
		if msgs[i] != want[i] {
			t.Fatalf("msg[%d]=%q want=%q", i, msgs[i], want[i])
		}
	}
}

func TestClipEmitsProgressOnColdQuery(t *testing.T) {
	asrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"text":     "Welcome back. Battery costs fell again.",
			"duration": 8.0,
			"language": "en",
			"words": []map[string]any{
				{"word": "Welcome", "start": 0.0, "end": 0.4},
				{"word": "back.", "start": 0.5, "end": 1.0},
				{"word": "Battery", "start": 5.0, "end": 5.5},
				{"word": "costs", "start": 5.6, "end": 6.0},
				{"word": "fell", "start": 6.1, "end": 6.4},
				{"word": "again.", "start": 6.5, "end": 7.0},
			},
		})
	}))
	defer asrSrv.Close()

	sumSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		content := `{"first":1,"last":1,"reason":"Matches query."}`
		if len(body.Messages) > 1 && strings.Contains(body.Messages[1].Content, "candidate clip") {
			content = `{"match":true,"first":1,"last":1,"reason":"Verified."}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": content}}},
		})
	}))
	defer sumSrv.Close()

	f := filepath.Join(t.TempDir(), "episode.wav")
	if err := os.WriteFile(f, []byte("RIFF...."), 0o600); err != nil {
		t.Fatal(err)
	}

	svc := New(config.Config{
		BaseURL:               asrSrv.URL,
		Model:                 "cohere-nano",
		MaxInFlight:           2,
		HTTPTimeout:           time.Minute,
		MaxDurationS:          3900,
		MaxFileSizeMB:         700,
		SummarizerBaseURL:     sumSrv.URL,
		SummarizerModel:       "local-llm",
		DigestAudioDir:        filepath.Join(t.TempDir(), "audio"),
		DigestAudioTTLMinutes: 30,
	}, slog.Default(), newMemMetaStore())
	svc.client.HTTPClient = asrSrv.Client()
	svc.summarizer = &summarizer.Client{BaseURL: sumSrv.URL, Model: "local-llm", HTTPClient: sumSrv.Client()}
	svc.clipMediaOps = &stubClipMedia{}

	var mu sync.Mutex
	var msgs []string
	_, err := svc.Clip(context.Background(), ClipRequest{
		Source:        f,
		Query:         "Battery costs fell again",
		SnapToSilence: false,
		OnProgress: func(_, _ float64, message string) {
			mu.Lock()
			msgs = append(msgs, message)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		"resolving audio source",
		"resolving clip inputs",
		"running ASR for word timestamps",
		"selecting clip range",
		"verifying clip range",
		"cutting clip MP3",
		"clip ready",
	}
	mu.Lock()
	defer mu.Unlock()
	if len(msgs) != len(want) {
		t.Fatalf("msgs=%#v want=%#v", msgs, want)
	}
	for i := range want {
		if msgs[i] != want[i] {
			t.Fatalf("msg[%d]=%q want=%q", i, msgs[i], want[i])
		}
	}
}

func TestAcquireSemQueueAndErrKind(t *testing.T) {
	svc := New(config.Config{Model: "cohere-nano", MaxInFlight: 1, HTTPTimeout: time.Minute}, slog.Default(), nil)
	svc.sem <- struct{}{}
	type res struct {
		ms      int64
		release func()
		err     error
	}
	done := make(chan res, 1)
	go func() {
		ms, rel, err := svc.acquireSem(context.Background(), "req-1", 0)
		done <- res{ms, rel, err}
	}()
	time.Sleep(25 * time.Millisecond)
	<-svc.sem
	r := <-done
	if r.err != nil || r.ms <= 0 || r.release == nil {
		t.Fatalf("acquire: %+v", r)
	}
	r.release()
	if _, rel, err := svc.acquireSem(context.Background(), "", 1); err != nil || rel == nil {
		t.Fatalf("second acquire: %v", err)
	} else {
		rel()
	}
	if got := aggregateQueues([]int64{5, 10, 0}); got != (queueStats{totalMs: 15, maxMs: 10}) {
		t.Fatalf("aggregate=%+v", got)
	}
	cases := map[error]string{
		ErrMetadataNotFound: "metadata_not_found",
		ErrContentChanged:   "content_changed",
		ErrMetadataDisabled: "metadata_disabled",
		context.Canceled:    "canceled",
	}
	for err, want := range cases {
		if got := errKind(err); got != want {
			t.Fatalf("errKind(%v)=%q want %q", err, got, want)
		}
	}
}
