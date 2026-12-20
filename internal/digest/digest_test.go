package digest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/media"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/summarizer"
)

type memTranscripts struct {
	text map[string]string
	dur  map[string]float64
	puts int
}

func (m *memTranscripts) GetTranscript(_ context.Context, key string) (string, float64, bool, error) {
	t, ok := m.text[key]
	return t, m.dur[key], ok, nil
}

func (m *memTranscripts) PutTranscript(_ context.Context, key, text string, durationS float64, _ string) error {
	if m.text == nil {
		m.text = map[string]string{}
		m.dur = map[string]float64{}
	}
	m.text[key] = text
	m.dur[key] = durationS
	m.puts++
	return nil
}

type memWords struct {
	words map[string][]captions.Word
	puts  int
}

func (m *memWords) GetWords(_ context.Context, key string) ([]captions.Word, bool, error) {
	w, ok := m.words[key]
	return w, ok, nil
}

func (m *memWords) PutWords(_ context.Context, key string, words []captions.Word) error {
	if m.words == nil {
		m.words = map[string][]captions.Word{}
	}
	m.words[key] = words
	m.puts++
	return nil
}

type memDigests struct {
	recs map[string]Record
	puts int
}

func (m *memDigests) GetDigest(_ context.Context, key string) (Record, bool, error) {
	r, ok := m.recs[key]
	return r, ok, nil
}

func (m *memDigests) PutDigest(_ context.Context, key string, rec Record) error {
	if m.recs == nil {
		m.recs = map[string]Record{}
	}
	m.recs[key] = rec
	m.puts++
	return nil
}

type fakeASR struct {
	calls int
	data  *TranscriptData
}

func (f *fakeASR) TranscribeVerbose(_ context.Context, _, _, _, _ string) (*TranscriptData, error) {
	f.calls++
	return f.data, nil
}

type fakeSummarizer struct {
	model         string
	fullCalls     int
	keepCalls     int
	abbrevCalls   int
	fullText      string
	abbrevText    string
	selections    []summarizer.KeepSelection
	lastKeptInput string
}

func (f *fakeSummarizer) ResolveModel(_ context.Context, override string) (string, error) {
	if override != "" {
		return override, nil
	}
	return f.model, nil
}

func (f *fakeSummarizer) FullSummary(_ context.Context, _, _ string) (string, error) {
	f.fullCalls++
	return f.fullText, nil
}

func (f *fakeSummarizer) ChooseKeepRanges(_ context.Context, _, _ string, _ []summarizer.Sentence) ([]summarizer.KeepSelection, error) {
	f.keepCalls++
	return f.selections, nil
}

func (f *fakeSummarizer) AbbreviatedSummary(_ context.Context, _, keptText string) (string, error) {
	f.abbrevCalls++
	f.lastKeptInput = keptText
	return f.abbrevText, nil
}

type fakeMedia struct {
	origDuration float64
	cutDuration  float64
	silence      []media.Span
	silenceErr   error
	cutCalls     int
	lastKeeps    []media.Span
	now          func() time.Time
}

func (f *fakeMedia) Probe(_ context.Context, path string) (*media.Probe, error) {
	if filepath.Ext(path) == ".mp3" {
		return &media.Probe{DurationS: f.cutDuration}, nil
	}
	return &media.Probe{DurationS: f.origDuration}, nil
}

func (f *fakeMedia) DetectSilence(_ context.Context, _ string) ([]media.Span, error) {
	if f.silenceErr != nil {
		return nil, f.silenceErr
	}
	return f.silence, nil
}

func (f *fakeMedia) CutAndJoinMP3(_ context.Context, _ string, keeps []media.Span, destPath string) error {
	f.cutCalls++
	f.lastKeeps = append([]media.Span(nil), keeps...)
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(destPath, []byte("ID3-fake-mp3"), 0o600); err != nil {
		return err
	}
	if f.now != nil {
		ts := f.now()
		_ = os.Chtimes(destPath, ts, ts)
	}
	return nil
}

func sampleWords() []captions.Word {
	return []captions.Word{
		{Word: "Welcome", Start: 0.0, End: 0.4},
		{Word: "back.", Start: 0.5, End: 1.0},
		{Word: "Buy", Start: 2.0, End: 2.4},
		{Word: "widgets", Start: 2.5, End: 3.0},
		{Word: "today.", Start: 3.1, End: 3.8},
		{Word: "Battery", Start: 5.0, End: 5.5},
		{Word: "costs", Start: 5.6, End: 6.0},
		{Word: "fell", Start: 6.1, End: 6.4},
		{Word: "again.", Start: 6.5, End: 7.0},
	}
}

func TestDigestCacheHitsAndExpiredMP3Rebuild(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	audioDir := filepath.Join(t.TempDir(), "digest-audio")
	audioStore := NewAudioStore(audioDir, 30*time.Minute)
	audioStore.Now = clock

	srcPath := filepath.Join(t.TempDir(), "episode.wav")
	if err := os.WriteFile(srcPath, []byte("RIFF"), 0o600); err != nil {
		t.Fatal(err)
	}

	transcripts := &memTranscripts{}
	words := &memWords{}
	digests := &memDigests{}
	asr := &fakeASR{
		data: &TranscriptData{
			Text:            "Welcome back. Buy widgets today. Battery costs fell again.",
			DurationSeconds: 10.0,
			Language:        "en",
			Words:           sampleWords(),
		},
	}
	sum := &fakeSummarizer{
		model:      "local-llm",
		fullText:   "Full summary of Episode 42.",
		abbrevText: "Short summary of kept claims.",
		selections: []summarizer.KeepSelection{
			{First: 0, Last: 0, HasIndices: true, Reason: "Short hello."},
			{First: 2, Last: 2, HasIndices: true, Reason: "Main claim."},
		},
	}
	med := &fakeMedia{
		origDuration: 10.0,
		cutDuration:  3.0,
		silence: []media.Span{
			{Start: 4.5, End: 4.9},
			{Start: 7.1, End: 7.5},
		},
		now: clock,
	}

	req := Request{
		Path:          srcPath,
		ContentHash:   "hash-ep-42",
		TranscriptKey: "tkey-42",
		Model:         "cohere-nano",
		Transcripts:   transcripts,
		Words:         words,
		Digests:       digests,
		Audio:         audioStore,
		ASR:           asr,
		Summarizer:    sum,
		Media:         med,
	}

	// 1. Cold run: computes everything and caches JSON + MP3.
	first, err := Run(context.Background(), req)
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	if first.ContentHash != "hash-ep-42" {
		t.Fatalf("expected ContentHash=hash-ep-42, got %q", first.ContentHash)
	}
	if first.FullSummary != "Full summary of Episode 42." || first.AbbreviatedSummary != "Short summary of kept claims." {
		t.Fatalf("unexpected summaries: %+v", first)
	}
	if first.AudioPath == "" {
		t.Fatal("expected AudioPath")
	}
	if _, err := os.Stat(first.AudioPath); err != nil {
		t.Fatalf("audio file missing: %v", err)
	}
	if asr.calls != 1 || sum.fullCalls != 1 || sum.keepCalls != 1 || sum.abbrevCalls != 1 || med.cutCalls != 1 {
		t.Fatalf("cold calls: asr=%d full=%d keep=%d abbrev=%d cut=%d",
			asr.calls, sum.fullCalls, sum.keepCalls, sum.abbrevCalls, med.cutCalls)
	}
	if first.CacheHits.FullSummary || first.CacheHits.KeepRanges || first.CacheHits.AbbreviatedSummary || first.CacheHits.Audio {
		t.Fatalf("cold run should not report digest cache hits: %+v", first.CacheHits)
	}
	// Verify kept text dropped the ad sentence ("Buy widgets today.").
	if sum.lastKeptInput != "Welcome back. Battery costs fell again." {
		t.Fatalf("kept text=%q", sum.lastKeptInput)
	}

	// 2. Second run within 30 minutes: reuses cached JSON and fresh MP3 with zero new work.
	now = now.Add(10 * time.Minute)
	second, err := Run(context.Background(), req)
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if asr.calls != 1 || sum.fullCalls != 1 || sum.keepCalls != 1 || sum.abbrevCalls != 1 || med.cutCalls != 1 {
		t.Fatalf("warm run repeated work: asr=%d full=%d keep=%d abbrev=%d cut=%d",
			asr.calls, sum.fullCalls, sum.keepCalls, sum.abbrevCalls, med.cutCalls)
	}
	if !second.CacheHits.FullSummary || !second.CacheHits.KeepRanges || !second.CacheHits.AbbreviatedSummary || !second.CacheHits.Audio {
		t.Fatalf("expected all digest cache hits: %+v", second.CacheHits)
	}

	// 3. After 31 minutes: MP3 expired, JSON still cached -> rebuild ONLY MP3.
	now = now.Add(21 * time.Minute)
	third, err := Run(context.Background(), req)
	if err != nil {
		t.Fatalf("third Run: %v", err)
	}
	if asr.calls != 1 || sum.fullCalls != 1 || sum.keepCalls != 1 || sum.abbrevCalls != 1 {
		t.Fatalf("expired MP3 should not transcribe or summarize again: asr=%d full=%d keep=%d abbrev=%d",
			asr.calls, sum.fullCalls, sum.keepCalls, sum.abbrevCalls)
	}
	if med.cutCalls != 2 {
		t.Fatalf("expected MP3 rebuild, cutCalls=%d", med.cutCalls)
	}
	if third.CacheHits.Audio {
		t.Fatal("expected audio cache miss after 30m expiry")
	}
	if !third.CacheHits.FullSummary || !third.CacheHits.KeepRanges || !third.CacheHits.AbbreviatedSummary {
		t.Fatalf("expected JSON cache hits on MP3 rebuild: %+v", third.CacheHits)
	}
}

func TestSilenceSnapFallbackDoesNotFail(t *testing.T) {
	audioStore := NewAudioStore(t.TempDir(), 30*time.Minute)
	srcPath := filepath.Join(t.TempDir(), "episode.wav")
	if err := os.WriteFile(srcPath, []byte("RIFF"), 0o600); err != nil {
		t.Fatal(err)
	}

	med := &fakeMedia{
		origDuration: 10.0,
		cutDuration:  2.0,
		silenceErr:   errors.New("silencedetect unavailable"),
	}
	sum := &fakeSummarizer{
		model:      "local-llm",
		fullText:   "Full.",
		abbrevText: "Short.",
		selections: []summarizer.KeepSelection{
			{First: 2, Last: 2, HasIndices: true, Reason: "Main claim."},
		},
	}
	asr := &fakeASR{
		data: &TranscriptData{
			Text:            "Welcome back. Buy widgets today. Battery costs fell again.",
			DurationSeconds: 10.0,
			Words:           sampleWords(),
		},
	}

	res, err := Run(context.Background(), Request{
		Path:          srcPath,
		ContentHash:   "hash-fallback",
		TranscriptKey: "tkey-fallback",
		Model:         "cohere-nano",
		Audio:         audioStore,
		ASR:           asr,
		Summarizer:    sum,
		Media:         med,
	})
	if err != nil {
		t.Fatalf("expected fallback without error, got: %v", err)
	}
	if len(res.KeepRanges) != 1 || res.KeepRanges[0].Start != 5.0 || res.KeepRanges[0].End != 7.0 {
		t.Fatalf("expected word-time fallback [5.0, 7.0], got %#v", res.KeepRanges)
	}
}

func TestAudioStoreCleanupAfter30Minutes(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store := NewAudioStore(dir, 30*time.Minute)
	store.Now = func() time.Time { return now }

	oldPath := store.Path("old-key")
	freshPath := store.Path("fresh-key")
	if err := os.WriteFile(oldPath, []byte("old-mp3"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(freshPath, []byte("fresh-mp3"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := now.Add(-31 * time.Minute)
	freshTime := now.Add(-10 * time.Minute)
	if err := os.Chtimes(oldPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(freshPath, freshTime, freshTime); err != nil {
		t.Fatal(err)
	}

	removed, err := store.CleanupExpired()
	if err != nil {
		t.Fatalf("CleanupExpired: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed=%d want 1", removed)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("expected old MP3 deleted, stat err=%v", err)
	}
	if _, err := os.Stat(freshPath); err != nil {
		t.Fatalf("expected fresh MP3 kept, stat err=%v", err)
	}
}

func TestAudioStoreNestedCleanupAndLookupPath(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store := NewAudioStore(dir, 30*time.Minute)
	store.Now = func() time.Time { return now }

	nestedDir := filepath.Join(dir, "example-podcast", "episode-42")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	clipPath := filepath.Join(nestedDir, "example-podcast-episode-42-quote-12345678.mp3")
	if err := os.WriteFile(clipPath, []byte("mp3"), 0o600); err != nil {
		t.Fatal(err)
	}
	freshTime := now.Add(-5 * time.Minute)
	if err := os.Chtimes(clipPath, freshTime, freshTime); err != nil {
		t.Fatal(err)
	}

	if got, _, ok := store.LookupPath(clipPath); !ok || got != clipPath {
		t.Fatalf("LookupPath fresh: got=%q ok=%v", got, ok)
	}
	// Paths outside Dir must be rejected.
	outside := filepath.Join(t.TempDir(), "other.mp3")
	_ = os.WriteFile(outside, []byte("mp3"), 0o600)
	if _, _, ok := store.LookupPath(outside); ok {
		t.Fatal("expected LookupPath to reject outside path")
	}

	// Expire and clean up nested file + empty parent directories.
	now = now.Add(35 * time.Minute)
	removed, err := store.CleanupExpired()
	if err != nil || removed != 1 {
		t.Fatalf("CleanupExpired removed=%d err=%v", removed, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "example-podcast")); !os.IsNotExist(err) {
		t.Fatalf("expected empty parent directory pruned, stat err=%v", err)
	}
}

func TestBuildSentencesAbbreviationsAndDecimals(t *testing.T) {
	makeWords := func(tokens ...string) []captions.Word {
		words := make([]captions.Word, 0, len(tokens))
		for i, tok := range tokens {
			words = append(words, captions.Word{
				Word:  tok,
				Start: float64(i),
				End:   float64(i) + 0.5,
			})
		}
		return words
	}

	cases := []struct {
		name   string
		tokens []string
		want   []string
	}{
		{
			name:   "acceptance criterion dr and us capital",
			tokens: []string{"Dr.", "Smith", "visited", "the", "U.S.", "capital."},
			want:   []string{"Dr. Smith visited the U.S. capital."},
		},
		{
			name:   "titles mr mrs ms prof sen st",
			tokens: []string{"Mr.", "Lee,", "Mrs.", "Kim,", "Ms.", "Ray,", "Prof.", "Wu,", "Sen.", "Fox,", "and", "St.", "Jude", "met."},
			want:   []string{"Mr. Lee, Mrs. Kim, Ms. Ray, Prof. Wu, Sen. Fox, and St. Jude met."},
		},
		{
			name:   "initials john f kennedy and jk rowling",
			tokens: []string{"John", "F.", "Kennedy", "and", "J.", "K.", "Rowling", "spoke."},
			want:   []string{"John F. Kennedy and J. K. Rowling spoke."},
		},
		{
			name:   "dotted acronyms am pm dc usa mid sentence",
			tokens: []string{"At", "9", "a.m.", "or", "2", "p.m.", "in", "D.C.", "area", "of", "the", "U.S.A.", "today."},
			want:   []string{"At 9 a.m. or 2 p.m. in D.C. area of the U.S.A. today."},
		},
		{
			name:   "dotted acronym at sentence end",
			tokens: []string{"We", "visited", "the", "U.S.", "Next", "week", "we", "left."},
			want:   []string{"We visited the U.S.", "Next week we left."},
		},
		{
			name:   "latin abbreviations eg ie vs",
			tokens: []string{"Tools,", "e.g.", "go,", "i.e.", "fast", "ones,", "vs.", "slow", "ones."},
			want:   []string{"Tools, e.g. go, i.e. fast ones, vs. slow ones."},
		},
		{
			name:   "suffix abbreviation inc mid sentence",
			tokens: []string{"Acme", "Inc.", "announced", "a", "new", "plan."},
			want:   []string{"Acme Inc. announced a new plan."},
		},
		{
			name:   "suffix abbreviation inc end of sentence",
			tokens: []string{"We", "met", "at", "Acme", "Inc.", "The", "firm", "grew."},
			want:   []string{"We met at Acme Inc.", "The firm grew."},
		},
		{
			name:   "inline decimals and version",
			tokens: []string{"Pi", "is", "3.14", "and", "cost", "$4.50", "on", "v2.0", "today."},
			want:   []string{"Pi is 3.14 and cost $4.50 on v2.0 today."},
		},
		{
			name:   "split decimal from asr",
			tokens: []string{"Pi", "is", "3.", "14", "roughly."},
			want:   []string{"Pi is 3. 14 roughly."},
		},
		{
			name:   "year end split",
			tokens: []string{"It", "started", "in", "2024.", "The", "next", "year", "was", "busy."},
			want:   []string{"It started in 2024.", "The next year was busy."},
		},
		{
			name:   "normal period exclamation question and quotes",
			tokens: []string{"First.", `Wait!"`, "(Really?)", "Yes."},
			want:   []string{"First.", `Wait!"`, "(Really?)", "Yes."},
		},
		{
			name:   "ellipsis mid sentence vs sentence end",
			tokens: []string{"Well...", "maybe", "later.", "Done...", "Next", "topic."},
			want:   []string{"Well... maybe later.", "Done...", "Next topic."},
		},
		{
			name:   "empty tokens skipped before next token lookahead",
			tokens: []string{"Dr.", " ", "", "Smith", "arrived."},
			want:   []string{"Dr. Smith arrived."},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sents := BuildSentences(makeWords(tc.tokens...))
			got := make([]string, len(sents))
			for i, s := range sents {
				got[i] = s.Text
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("BuildSentences(%q)\ngot:  %#v\nwant: %#v", strings.Join(tc.tokens, " "), got, tc.want)
			}
		})
	}
}

type parallelTestMedia struct {
	fakeMedia
	onDetectSilence func(ctx context.Context)
	onCut           func(ctx context.Context)
}

func (m *parallelTestMedia) DetectSilence(ctx context.Context, path string) ([]media.Span, error) {
	if m.onDetectSilence != nil {
		m.onDetectSilence(ctx)
	}
	return m.fakeMedia.DetectSilence(ctx, path)
}

func (m *parallelTestMedia) CutAndJoinMP3(ctx context.Context, srcPath string, keeps []media.Span, destPath string) error {
	if m.onCut != nil {
		m.onCut(ctx)
	}
	return m.fakeMedia.CutAndJoinMP3(ctx, srcPath, keeps, destPath)
}

type parallelTestSummarizer struct {
	fakeSummarizer
	onFull   func(ctx context.Context) error
	onAbbrev func(ctx context.Context) error
}

func (s *parallelTestSummarizer) FullSummary(ctx context.Context, model, transcript string) (string, error) {
	if s.onFull != nil {
		if err := s.onFull(ctx); err != nil {
			return "", err
		}
	}
	return s.fakeSummarizer.FullSummary(ctx, model, transcript)
}

func (s *parallelTestSummarizer) AbbreviatedSummary(ctx context.Context, model, kept string) (string, error) {
	if s.onAbbrev != nil {
		if err := s.onAbbrev(ctx); err != nil {
			return "", err
		}
	}
	return s.fakeSummarizer.AbbreviatedSummary(ctx, model, kept)
}

func TestRunParallelStagesAndTimings(t *testing.T) {
	audioDir := t.TempDir()
	srcFile := filepath.Join(t.TempDir(), "ep.mp3")
	if err := os.WriteFile(srcFile, []byte("fake"), 0o600); err != nil {
		t.Fatal(err)
	}

	silenceStarted := make(chan struct{})
	fullSawSilence := make(chan bool, 1)
	cutStarted := make(chan struct{})
	abbrevSawCut := make(chan bool, 1)

	med := &parallelTestMedia{
		fakeMedia: fakeMedia{origDuration: 10, cutDuration: 4},
		onDetectSilence: func(_ context.Context) {
			close(silenceStarted)
		},
		onCut: func(_ context.Context) {
			close(cutStarted)
		},
	}
	sum := &parallelTestSummarizer{
		fakeSummarizer: fakeSummarizer{
			model:      "test-llm",
			fullText:   "Full summary.",
			abbrevText: "Short summary.",
			selections: []summarizer.KeepSelection{{First: 0, Last: 0, HasIndices: true, Reason: "keep"}},
		},
		onFull: func(ctx context.Context) error {
			select {
			case <-silenceStarted:
				fullSawSilence <- true
			case <-time.After(2 * time.Second):
				fullSawSilence <- false
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		},
		onAbbrev: func(ctx context.Context) error {
			select {
			case <-cutStarted:
				abbrevSawCut <- true
			case <-time.After(2 * time.Second):
				abbrevSawCut <- false
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		},
	}

	res, err := Run(context.Background(), Request{
		Path:          srcFile,
		ContentHash:   "hash-parallel",
		TranscriptKey: "tkey-parallel",
		Model:         "cohere-nano",
		Transcripts:   &memTranscripts{},
		Words:         &memWords{},
		Digests:       &memDigests{},
		Audio:         NewAudioStore(audioDir, 30*time.Minute),
		ASR:           &fakeASR{data: &TranscriptData{Text: "Hello world.", DurationSeconds: 10, Words: sampleWords()}},
		Summarizer:    sum,
		Media:         med,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !<-fullSawSilence {
		t.Fatal("expected DetectSilence to run concurrently with FullSummary")
	}
	if !<-abbrevSawCut {
		t.Fatal("expected CutAndJoinMP3 to run concurrently with AbbreviatedSummary")
	}
	if res.Timings.ASRMs < 0 || res.Timings.FullSummaryMs < 0 || res.Timings.KeepRangesMs < 0 ||
		res.Timings.SilenceMs < 0 || res.Timings.AudioCutMs < 0 || res.Timings.AbbrevMs < 0 {
		t.Fatalf("unexpected negative stage timing: %+v", res.Timings)
	}
}

func TestRunCancelsSilenceOnSummaryError(t *testing.T) {
	audioDir := t.TempDir()
	srcFile := filepath.Join(t.TempDir(), "ep.mp3")
	if err := os.WriteFile(srcFile, []byte("fake"), 0o600); err != nil {
		t.Fatal(err)
	}

	silenceCancelled := make(chan bool, 1)
	silenceStarted := make(chan struct{})
	med := &parallelTestMedia{
		fakeMedia: fakeMedia{origDuration: 10, cutDuration: 4},
		onDetectSilence: func(ctx context.Context) {
			close(silenceStarted)
			<-ctx.Done()
			silenceCancelled <- true
		},
	}
	sum := &parallelTestSummarizer{
		fakeSummarizer: fakeSummarizer{model: "test-llm"},
		onFull: func(_ context.Context) error {
			<-silenceStarted
			return errors.New("boom")
		},
	}

	_, err := Run(context.Background(), Request{
		Path:          srcFile,
		ContentHash:   "hash-cancel",
		TranscriptKey: "tkey-cancel",
		Model:         "cohere-nano",
		Transcripts:   &memTranscripts{},
		Words:         &memWords{},
		Digests:       &memDigests{},
		Audio:         NewAudioStore(audioDir, 30*time.Minute),
		ASR:           &fakeASR{data: &TranscriptData{Text: "Hello world.", DurationSeconds: 10, Words: sampleWords()}},
		Summarizer:    sum,
		Media:         med,
	})
	if err == nil {
		t.Fatal("expected error from FullSummary")
	}
	select {
	case got := <-silenceCancelled:
		if !got {
			t.Fatal("expected silence goroutine cancellation")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for silence goroutine cancellation")
	}
}

func TestRunLogsDigestTimings(t *testing.T) {
	var buf bytes.Buffer
	srcPath := filepath.Join(t.TempDir(), "episode.wav")
	if err := os.WriteFile(srcPath, []byte("RIFF"), 0o600); err != nil {
		t.Fatal(err)
	}
	req := Request{
		Path:          srcPath,
		ContentHash:   "hash-timings",
		TranscriptKey: "tkey-timings",
		Model:         "cohere-nano",
		Transcripts:   &memTranscripts{},
		Words:         &memWords{},
		Digests:       &memDigests{},
		Audio:         NewAudioStore(filepath.Join(t.TempDir(), "digest-audio"), 30*time.Minute),
		ASR: &fakeASR{data: &TranscriptData{
			Text: "Welcome back. Battery costs fell again.", DurationSeconds: 10, Language: "en", Words: sampleWords(),
		}},
		Summarizer: &fakeSummarizer{
			model: "local-llm", fullText: "Full.", abbrevText: "Short.",
			selections: []summarizer.KeepSelection{{First: 0, Last: 0, HasIndices: true}, {First: 2, Last: 2, HasIndices: true}},
		},
		Media:     &fakeMedia{origDuration: 10, cutDuration: 3},
		Log:       slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		RequestID: "req-timings",
	}
	if _, err := Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{`"msg":"digest timings"`, `"level":"DEBUG"`, `"request_id":"req-timings"`, `"asr_ms"`, `"total_ms"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %s in %s", want, out)
		}
	}
	if strings.Contains(out, "Welcome back") || strings.Contains(out, "Full.") {
		t.Fatalf("digest timings leaked content: %s", out)
	}
}

type memDigestsByHash struct {
	memDigests
	byHash map[string]struct {
		key string
		rec Record
	}
}

func (m *memDigestsByHash) GetLatestDigestByHash(_ context.Context, contentHash string) (string, Record, bool, error) {
	v, ok := m.byHash[contentHash]
	return v.key, v.rec, ok, nil
}

type failingModelSummarizer struct {
	fakeSummarizer
	err error
}

func (f *failingModelSummarizer) ResolveModel(_ context.Context, _ string) (string, error) {
	return "", f.err
}

func TestRunFallsBackToCachedDigestWhenResolveModelFails(t *testing.T) {
	srcPath := filepath.Join(t.TempDir(), "episode.wav")
	if err := os.WriteFile(srcPath, []byte("RIFF"), 0o600); err != nil {
		t.Fatal(err)
	}
	cachedRec := Record{
		FullSummary:        "Cached full summary.",
		AbbreviatedSummary: "Cached short summary.",
		KeepRanges:         []KeepRange{{Start: 0, End: 3, Reason: "Intro."}},
	}
	store := &memDigestsByHash{
		byHash: map[string]struct {
			key string
			rec Record
		}{
			"hash-offline": {key: "cached-key-1", rec: cachedRec},
		},
	}
	sum := &failingModelSummarizer{err: errors.New("summarizer: models status 401")}
	res, err := Run(context.Background(), Request{
		Path:          srcPath,
		ContentHash:   "hash-offline",
		TranscriptKey: "tkey-offline",
		Model:         "cohere-nano",
		Transcripts:   &memTranscripts{},
		Words:         &memWords{},
		Digests:       store,
		Audio:         NewAudioStore(filepath.Join(t.TempDir(), "digest-audio"), 30*time.Minute),
		ASR:           &fakeASR{},
		Summarizer:    sum,
		Media:         &fakeMedia{origDuration: 10, cutDuration: 3},
	})
	if err != nil {
		t.Fatalf("expected offline cached digest success, got %v", err)
	}
	if res.FullSummary != cachedRec.FullSummary || res.AbbreviatedSummary != cachedRec.AbbreviatedSummary {
		t.Fatalf("unexpected summaries: %+v", res)
	}
	if !res.CacheHits.FullSummary || !res.CacheHits.KeepRanges || !res.CacheHits.AbbreviatedSummary {
		t.Fatalf("expected all digest cache hits, got %+v", res.CacheHits)
	}
	if res.SummarizerModel != "cached" {
		t.Fatalf("summarizer_model=%q, want cached", res.SummarizerModel)
	}
	if sum.fullCalls != 0 || sum.keepCalls != 0 || sum.abbrevCalls != 0 {
		t.Fatalf("expected zero summarizer LLM calls, got full=%d keep=%d abbrev=%d", sum.fullCalls, sum.keepCalls, sum.abbrevCalls)
	}
}

func TestRunReusesLatestDigestByHashWhenModelNotSpecified(t *testing.T) {
	srcPath := filepath.Join(t.TempDir(), "episode.wav")
	if err := os.WriteFile(srcPath, []byte("RIFF"), 0o600); err != nil {
		t.Fatal(err)
	}
	cachedRec := Record{
		FullSummary:        "Cached full summary.",
		AbbreviatedSummary: "Cached short summary.",
		KeepRanges:         []KeepRange{{Start: 0, End: 3, Reason: "Intro."}},
	}
	store := &memDigestsByHash{
		byHash: map[string]struct {
			key string
			rec Record
		}{
			"hash-slot": {key: "old-model-key", rec: cachedRec},
		},
	}
	sum := &fakeSummarizer{model: "new-default-model"}
	res, err := Run(context.Background(), Request{
		Path:          srcPath,
		ContentHash:   "hash-slot",
		TranscriptKey: "tkey-slot",
		Model:         "cohere-nano",
		Transcripts:   &memTranscripts{},
		Words:         &memWords{},
		Digests:       store,
		Audio:         NewAudioStore(filepath.Join(t.TempDir(), "digest-audio"), 30*time.Minute),
		ASR:           &fakeASR{},
		Summarizer:    sum,
		Media:         &fakeMedia{origDuration: 10, cutDuration: 3},
	})
	if err != nil {
		t.Fatalf("expected cached digest reuse, got %v", err)
	}
	if res.FullSummary != cachedRec.FullSummary || res.AbbreviatedSummary != cachedRec.AbbreviatedSummary {
		t.Fatalf("unexpected summaries: %+v", res)
	}
	if !res.CacheHits.FullSummary || !res.CacheHits.KeepRanges || !res.CacheHits.AbbreviatedSummary {
		t.Fatalf("expected all digest cache hits, got %+v", res.CacheHits)
	}
	if res.SummarizerModel != "cached" {
		t.Fatalf("summarizer_model=%q, want cached", res.SummarizerModel)
	}
	if sum.fullCalls != 0 || sum.keepCalls != 0 || sum.abbrevCalls != 0 {
		t.Fatalf("expected zero summarizer LLM calls, got full=%d keep=%d abbrev=%d", sum.fullCalls, sum.keepCalls, sum.abbrevCalls)
	}
}

func TestRunBypassesLatestDigestByHashWhenModelExplicit(t *testing.T) {
	srcPath := filepath.Join(t.TempDir(), "episode.wav")
	if err := os.WriteFile(srcPath, []byte("RIFF"), 0o600); err != nil {
		t.Fatal(err)
	}
	cachedRec := Record{
		FullSummary:        "Old cached full summary.",
		AbbreviatedSummary: "Old cached short summary.",
		KeepRanges:         []KeepRange{{Start: 0, End: 3, Reason: "Intro."}},
	}
	store := &memDigestsByHash{
		byHash: map[string]struct {
			key string
			rec Record
		}{
			"hash-override": {key: "old-model-key", rec: cachedRec},
		},
	}
	sum := &fakeSummarizer{
		model:      "explicit-model",
		fullText:   "New full summary.",
		abbrevText: "New short summary.",
		selections: []summarizer.KeepSelection{{First: 0, Last: 0, HasIndices: true, Reason: "Intro."}},
	}
	asr := &fakeASR{
		data: &TranscriptData{
			Text:            "Hello world.",
			DurationSeconds: 10,
			Words: []captions.Word{
				{Word: "Hello", Start: 0, End: 1},
				{Word: "world.", Start: 1, End: 3},
			},
		},
	}
	res, err := Run(context.Background(), Request{
		Path:            srcPath,
		ContentHash:     "hash-override",
		TranscriptKey:   "tkey-override",
		Model:           "cohere-nano",
		SummarizerModel: "explicit-model",
		Transcripts:     &memTranscripts{},
		Words:           &memWords{},
		Digests:         store,
		Audio:           NewAudioStore(filepath.Join(t.TempDir(), "digest-audio"), 30*time.Minute),
		ASR:             asr,
		Summarizer:      sum,
		Media:           &fakeMedia{origDuration: 10, cutDuration: 3},
	})
	if err != nil {
		t.Fatalf("expected explicit model digest success, got %v", err)
	}
	if res.SummarizerModel != "explicit-model" {
		t.Fatalf("summarizer_model=%q, want explicit-model", res.SummarizerModel)
	}
	if res.CacheHits.FullSummary || res.CacheHits.KeepRanges || res.CacheHits.AbbreviatedSummary {
		t.Fatalf("expected cache miss on explicit model override, got %+v", res.CacheHits)
	}
	if sum.fullCalls != 1 || sum.keepCalls != 1 || sum.abbrevCalls != 1 {
		t.Fatalf("expected 1 call per summarizer stage, got full=%d keep=%d abbrev=%d", sum.fullCalls, sum.keepCalls, sum.abbrevCalls)
	}
}
