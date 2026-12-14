package transcribe

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/clip"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/config"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/digest"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/media"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/source"
)

type memMetaStore struct {
	transcripts map[string]Entry
	words       map[string][]captions.Word
	digests     map[string]digest.Record
	clips       map[string]clip.Record
	meta        map[string]AudioMetadata
}

func newMemMetaStore() *memMetaStore {
	return &memMetaStore{
		transcripts: map[string]Entry{},
		words:       map[string][]captions.Word{},
		digests:     map[string]digest.Record{},
		clips:       map[string]clip.Record{},
		meta:        map[string]AudioMetadata{},
	}
}

func (m *memMetaStore) Get(_ context.Context, key string) (Entry, bool, error) {
	e, ok := m.transcripts[key]
	return e, ok, nil
}

func (m *memMetaStore) Put(_ context.Context, e Entry) error {
	m.transcripts[e.Key] = e
	return nil
}

func (m *memMetaStore) GetWords(_ context.Context, key string) ([]captions.Word, bool, error) {
	w, ok := m.words[key]
	return w, ok, nil
}

func (m *memMetaStore) PutWords(_ context.Context, key string, words []captions.Word) error {
	m.words[key] = words
	return nil
}

func (m *memMetaStore) GetDigest(_ context.Context, key string) (digest.Record, bool, error) {
	r, ok := m.digests[key]
	return r, ok, nil
}

func (m *memMetaStore) PutDigest(_ context.Context, key string, rec digest.Record) error {
	m.digests[key] = rec
	return nil
}

func (m *memMetaStore) GetClip(_ context.Context, key string) (clip.Record, bool, error) {
	r, ok := m.clips[key]
	return r, ok, nil
}

func (m *memMetaStore) PutClip(_ context.Context, key string, rec clip.Record) error {
	m.clips[key] = rec
	return nil
}

func (m *memMetaStore) GetMetadata(_ context.Context, hash string) (AudioMetadata, bool, error) {
	v, ok := m.meta[hash]
	return v, ok, nil
}

func (m *memMetaStore) UpsertMetadata(_ context.Context, rec AudioMetadata) error {
	if prev, ok := m.meta[rec.ContentHash]; ok {
		if rec.SourceURL == "" {
			rec.SourceURL = prev.SourceURL
		}
		if rec.SourcePath == "" {
			rec.SourcePath = prev.SourcePath
		}
		if rec.PodcastSlug == "" || rec.PodcastSlug == "podcast" {
			rec.PodcastName = prev.PodcastName
			rec.PodcastSlug = prev.PodcastSlug
		}
		if rec.EpisodeSlug == "" || rec.EpisodeSlug == "episode" {
			rec.EpisodeName = prev.EpisodeName
			rec.EpisodeSlug = prev.EpisodeSlug
		}
	}
	m.meta[rec.ContentHash] = rec
	return nil
}

func (m *memMetaStore) SearchMetadata(_ context.Context, q MetadataQuery) ([]MetadataMatch, error) {
	out := []MetadataMatch{}
	for _, v := range m.meta {
		if q.ContentHash != "" && v.ContentHash != q.ContentHash {
			continue
		}
		if q.Podcast != "" && !strings.Contains(strings.ToLower(v.PodcastSlug), strings.ToLower(q.Podcast)) {
			continue
		}
		out = append(out, MetadataMatch{AudioMetadata: v})
	}
	return out, nil
}

type stubClipMedia struct {
	tags     media.Tags
	cutCalls int
}

func (s *stubClipMedia) Probe(_ context.Context, _ string) (*media.Probe, error) {
	return &media.Probe{DurationS: 60}, nil
}

func (s *stubClipMedia) DetectSilenceRange(_ context.Context, _ string, _, _ float64) ([]media.Span, error) {
	return nil, nil
}

func (s *stubClipMedia) CutMP3(_ context.Context, _ string, _ media.Span, destPath string) error {
	s.cutCalls++
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(destPath, []byte("ID3-clip"), 0o600)
}

func (s *stubClipMedia) ReadTags(_ context.Context, _ string) (media.Tags, error) {
	return s.tags, nil
}

func TestClipByContentHashReRetrievesURLAndDetectsDAI(t *testing.T) {
	var body atomic.Value
	body.Store([]byte("episode-42-original-audio-bytes"))
	var status atomic.Int32
	var audioHits atomic.Int32
	status.Store(http.StatusOK)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		audioHits.Add(1)
		code := int(status.Load())
		if code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		_, _ = w.Write(body.Load().([]byte))
	}))
	defer srv.Close()

	store := newMemMetaStore()
	clipMedia := &stubClipMedia{}
	svc := New(config.Config{
		Model:                 "cohere-nano",
		MaxInFlight:           1,
		MaxFileSizeMB:         10,
		HTTPTimeout:           time.Minute,
		DigestAudioDir:        t.TempDir(),
		DigestAudioTTLMinutes: 30,
		AllowPrivateURLs:      true,
	}, slog.Default(), store)
	svc.clipMediaOps = clipMedia

	ctx := context.Background()
	start, end := 2.0, 8.0
	first, err := svc.Clip(ctx, ClipRequest{
		Source:        srv.URL + "/episode-42.mp3",
		Podcast:       "Example Podcast",
		Episode:       "Episode 42",
		StartSeconds:  &start,
		EndSeconds:    &end,
		SnapToSilence: false,
	})
	if err != nil {
		t.Fatalf("first clip: %v", err)
	}
	if !strings.Contains(first.AudioPath, filepath.Join("example-podcast", "episode-42")) {
		t.Fatalf("expected caller-hinted nested path, got %q", first.AudioPath)
	}

	// Lookup finds the stored episode metadata.
	found, err := svc.Lookup(ctx, MetadataQuery{Podcast: "example"})
	if err != nil || found.Count != 1 {
		t.Fatalf("lookup count=%d err=%v", found.Count, err)
	}
	hash := found.Matches[0].ContentHash

	// Re-retrieve via content_hash for an uncached range when URL serves identical bytes: succeeds cleanly.
	start2, end2 := 10.0, 15.0
	second, err := svc.Clip(ctx, ClipRequest{
		ContentHash:   hash,
		StartSeconds:  &start2,
		EndSeconds:    &end2,
		SnapToSilence: false,
	})
	if err != nil {
		t.Fatalf("re-retrieve clip: %v", err)
	}
	if !strings.Contains(second.AudioPath, filepath.Join("example-podcast", "episode-42")) {
		t.Fatalf("second path=%q", second.AudioPath)
	}
	if second.ContentHash != hash {
		t.Fatalf("second content_hash=%q want %q", second.ContentHash, hash)
	}

	// Warm hit on the exact same range [10.0, 15.0]: zero HTTP requests.
	hitsBeforeWarm := audioHits.Load()
	warm, err := svc.Clip(ctx, ClipRequest{
		ContentHash:   hash,
		StartSeconds:  &start2,
		EndSeconds:    &end2,
		SnapToSilence: false,
	})
	if err != nil {
		t.Fatalf("warm clip: %v", err)
	}
	if !warm.CacheHits.Clip || !warm.CacheHits.Audio {
		t.Fatalf("expected warm clip+audio cache hit, got %+v", warm.CacheHits)
	}
	if audioHits.Load() != hitsBeforeWarm {
		t.Fatalf("expected 0 HTTP requests on warm clip hit, got %d", audioHits.Load()-hitsBeforeWarm)
	}

	// DAI change on uncached range [20.0, 25.0]: URL returns different bytes -> must fail with ErrContentChanged, not cut.
	start3, end3 := 20.0, 25.0
	cutsBefore := clipMedia.cutCalls
	body.Store([]byte("episode-42-with-different-dynamic-ad-inserted"))
	_, err = svc.Clip(ctx, ClipRequest{
		ContentHash:   hash,
		StartSeconds:  &start3,
		EndSeconds:    &end3,
		SnapToSilence: false,
	})
	if !errors.Is(err, ErrContentChanged) {
		t.Fatalf("expected ErrContentChanged, got %v", err)
	}
	if clipMedia.cutCalls != cutsBefore {
		t.Fatalf("expected no cut on hash mismatch, cutCalls=%d", clipMedia.cutCalls)
	}

	// Dead URL on uncached range -> must fail with source.ErrSourceUnavailable.
	status.Store(http.StatusGone)
	_, err = svc.Clip(ctx, ClipRequest{
		ContentHash:   hash,
		StartSeconds:  &start3,
		EndSeconds:    &end3,
		SnapToSilence: false,
	})
	if !errors.Is(err, source.ErrSourceUnavailable) || !strings.Contains(err.Error(), "status=410") {
		t.Fatalf("expected ErrSourceUnavailable with status=410, got %v", err)
	}
}

func TestClipByContentHashReportsMissingLocalFile(t *testing.T) {
	dir := t.TempDir()
	localFile := filepath.Join(dir, "ep.mp3")
	if err := os.WriteFile(localFile, []byte("local-audio-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	store := newMemMetaStore()
	svc := New(config.Config{
		Model:                 "cohere-nano",
		MaxInFlight:           1,
		MaxFileSizeMB:         10,
		HTTPTimeout:           time.Minute,
		DigestAudioDir:        t.TempDir(),
		DigestAudioTTLMinutes: 30,
		AllowPrivateURLs:      true,
	}, slog.Default(), store)
	svc.clipMediaOps = &stubClipMedia{}

	ctx := context.Background()
	start, end := 1.0, 4.0
	if _, err := svc.Clip(ctx, ClipRequest{
		Source:        localFile,
		Podcast:       "Example Podcast",
		Episode:       "Episode 42",
		StartSeconds:  &start,
		EndSeconds:    &end,
		SnapToSilence: false,
	}); err != nil {
		t.Fatalf("initial local clip: %v", err)
	}

	found, err := svc.Lookup(ctx, MetadataQuery{})
	if err != nil || found.Count != 1 {
		t.Fatalf("lookup: %+v err=%v", found, err)
	}
	hash := found.Matches[0].ContentHash

	// Delete the local file; re-clipping an uncached range by content_hash must report ErrSourceNotFound naming the path.
	if err := os.Remove(localFile); err != nil {
		t.Fatal(err)
	}
	start2, end2 := 5.0, 8.0
	_, err = svc.Clip(ctx, ClipRequest{
		ContentHash:   hash,
		StartSeconds:  &start2,
		EndSeconds:    &end2,
		SnapToSilence: false,
	})
	if !errors.Is(err, source.ErrSourceNotFound) || !strings.Contains(err.Error(), localFile) {
		t.Fatalf("expected ErrSourceNotFound naming %q, got %v", localFile, err)
	}
}

func TestLookupRequiresCache(t *testing.T) {
	svc := New(config.Config{Model: "cohere-nano", MaxInFlight: 1, HTTPTimeout: time.Minute}, slog.Default(), nil)
	_, err := svc.Lookup(context.Background(), MetadataQuery{})
	if !errors.Is(err, ErrMetadataDisabled) {
		t.Fatalf("expected ErrMetadataDisabled, got %v", err)
	}
}
