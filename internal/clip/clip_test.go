package clip

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/digest"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/media"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/summarizer"
)

type memWords struct {
	words map[string][]captions.Word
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
	return nil
}

type memClips struct {
	recs map[string]Record
	puts int
}

func (m *memClips) GetClip(_ context.Context, key string) (Record, bool, error) {
	r, ok := m.recs[key]
	return r, ok, nil
}

func (m *memClips) PutClip(_ context.Context, key string, rec Record) error {
	if m.recs == nil {
		m.recs = map[string]Record{}
	}
	m.recs[key] = rec
	m.puts++
	return nil
}

type fakeASR struct {
	calls int
	data  *digest.TranscriptData
}

func (f *fakeASR) TranscribeVerbose(_ context.Context, _, _, _, _ string) (*digest.TranscriptData, error) {
	f.calls++
	return f.data, nil
}

type fakeSelector struct {
	chooseCalls int
	verifyCalls int
	choice      summarizer.ClipChoice
	verdict     summarizer.ClipVerdict
}

func (f *fakeSelector) ResolveModel(_ context.Context, override string) (string, error) {
	if override != "" {
		return override, nil
	}
	return "local-llm", nil
}

func (f *fakeSelector) ChooseClipRange(_ context.Context, _, _ string, _ []summarizer.Sentence, _ float64, _, _ int, _ bool) (summarizer.ClipChoice, error) {
	f.chooseCalls++
	return f.choice, nil
}

func (f *fakeSelector) VerifyClipRange(_ context.Context, _, _ string, _ []summarizer.Sentence, _, _ int) (summarizer.ClipVerdict, error) {
	f.verifyCalls++
	return f.verdict, nil
}

type fakeMedia struct {
	tags         media.Tags
	origDuration float64
	cutDuration  float64
	silence      []media.Span
	silenceErr   error
	silenceCalls int
	silenceStart float64
	silenceEnd   float64
	cutCalls     int
	lastSpan     media.Span
	now          func() time.Time
}

func (f *fakeMedia) Probe(_ context.Context, path string) (*media.Probe, error) {
	if strings.HasSuffix(path, ".mp3") {
		return &media.Probe{DurationS: f.cutDuration}, nil
	}
	return &media.Probe{DurationS: f.origDuration}, nil
}

func (f *fakeMedia) DetectSilenceRange(_ context.Context, _ string, start, end float64) ([]media.Span, error) {
	f.silenceCalls++
	f.silenceStart = start
	f.silenceEnd = end
	if f.silenceErr != nil {
		return nil, f.silenceErr
	}
	return f.silence, nil
}

func (f *fakeMedia) ReadTags(context.Context, string) (media.Tags, error) {
	return f.tags, nil
}

func (f *fakeMedia) CutMP3(_ context.Context, _ string, span media.Span, destPath string) error {
	f.cutCalls++
	f.lastSpan = span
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
		{Word: "Acme", Start: 2.0, End: 2.4},
		{Word: "submitted", Start: 2.5, End: 3.0},
		{Word: "a", Start: 3.1, End: 3.2},
		{Word: "delayed", Start: 3.3, End: 3.8},
		{Word: "report.", Start: 3.9, End: 4.4},
		{Word: "Battery", Start: 6.0, End: 6.5},
		{Word: "costs", Start: 6.6, End: 7.0},
		{Word: "fell.", Start: 7.1, End: 7.6},
	}
}

func TestNameClipUsesPodcastEpisodeAndShortSlug(t *testing.T) {
	ep := ResolveEpisodeNames(
		media.Tags{Album: "Example Podcast", Title: "Episode 42"},
		"https://example.com/episode-42.mp3",
		"",
		"",
	)
	got := NameClip(
		ep.PodcastSlug,
		ep.EpisodeSlug,
		"There are two kinds of tools that stay useful.",
		"",
		12,
		18,
		"abcdef1234567890",
	)
	if got.Podcast != "example-podcast" || got.Episode != "episode-42" {
		t.Fatalf("names=%#v", got)
	}
	if got.Filename != "example-podcast-episode-42-there-are-two-kinds-of-tools-abcdef12.mp3" {
		t.Fatalf("filename=%q", got.Filename)
	}
	if got.RelativePath() != filepath.Join("example-podcast", "episode-42", got.Filename) {
		t.Fatalf("path=%q", got.RelativePath())
	}
}

func TestResolveEpisodeNamesPrecedenceAndUnicode(t *testing.T) {
	// Caller hints win over container tags.
	ep := ResolveEpisodeNames(
		media.Tags{Album: "Tag Show", Title: "Tag Ep"},
		"/tmp/file.mp3",
		"Caller Show",
		"Episode 99",
	)
	if ep.PodcastSlug != "caller-show" || ep.EpisodeSlug != "episode-99" {
		t.Fatalf("hints=%#v", ep)
	}

	// AlbumArtist and Artist are used when Show and Album are empty.
	ep2 := ResolveEpisodeNames(
		media.Tags{AlbumArtist: "Tech Talks", Artist: "Fallback Host"},
		"https://example.com/ep-10.mp3",
		"",
		"",
	)
	if ep2.PodcastSlug != "tech-talks" || ep2.EpisodeSlug != "ep-10" {
		t.Fatalf("album_artist=%#v", ep2)
	}

	// Generic local parent dir ("tmp") is skipped; Unicode stays ASCII-safe.
	ep3 := ResolveEpisodeNames(
		media.Tags{Artist: "Café ☕ Show", Title: "Über Episode"},
		"/tmp/audio.mp3",
		"",
		"",
	)
	if ep3.PodcastSlug != "caf-show" || ep3.EpisodeSlug != "ber-episode" {
		t.Fatalf("unicode=%#v", ep3)
	}
}

func TestQueryClipWritesNestedReadablePath(t *testing.T) {
	audioDir := filepath.Join(t.TempDir(), "clips")
	sel := &fakeSelector{
		choice:  summarizer.ClipChoice{First: 1, Last: 1, Reason: "Match."},
		verdict: summarizer.ClipVerdict{Match: true, First: 1, Last: 1, Reason: "Verified.", HasRange: true},
	}
	out, err := Run(context.Background(), Request{
		Path:          "episode.wav",
		SourceHint:    "https://example.com/show.mp3",
		ContentHash:   "abc",
		TranscriptKey: "words-1",
		Query:         "Acme submitted a delayed report",
		Words:         &memWords{words: map[string][]captions.Word{"words-1": sampleWords()}},
		Clips:         &memClips{},
		Audio:         digest.NewAudioStore(audioDir, 30*time.Minute),
		Selector:      sel,
		Media: &fakeMedia{
			origDuration: 10,
			cutDuration:  2.4,
			tags:         media.Tags{Album: "Example Podcast", Title: "Episode 42"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.ContentHash != "abc" {
		t.Fatalf("content_hash=%q", out.ContentHash)
	}
	rel, err := filepath.Rel(audioDir, out.AudioPath)
	if err != nil {
		t.Fatal(err)
	}
	wantDir := filepath.Join("example-podcast", "episode-42")
	if filepath.Dir(rel) != wantDir {
		t.Fatalf("rel=%q", rel)
	}
	base := filepath.Base(rel)
	if !strings.HasPrefix(base, "example-podcast-episode-42-") || !strings.HasSuffix(base, ".mp3") {
		t.Fatalf("base=%q", base)
	}
}

func TestAnchorQuoteFindsContainedPhrase(t *testing.T) {
	sents := digest.BuildSentences(sampleWords())
	first, last, ok := AnchorQuote("Acme submitted a delayed report", sents)
	if !ok || first != 1 || last != 1 {
		t.Fatalf("anchor first=%d last=%d ok=%v sents=%#v", first, last, ok, sents)
	}
}

func TestTimestampClipSkipsModelAndASR(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	audio := digest.NewAudioStore(filepath.Join(t.TempDir(), "clips"), 30*time.Minute)
	asr := &fakeASR{}
	sel := &fakeSelector{}
	mediaOps := &fakeMedia{origDuration: 10, cutDuration: 2}
	start, end := 2.0, 4.4
	out, err := Run(context.Background(), Request{
		Path:          "episode.wav",
		ContentHash:   "abc",
		TranscriptKey: "words-1",
		Model:         "cohere-nano",
		StartSeconds:  &start,
		EndSeconds:    &end,
		SnapToSilence: true,
		Words:         &memWords{},
		Clips:         &memClips{},
		Audio:         audio,
		ASR:           asr,
		Selector:      sel,
		Media:         mediaOps,
		Log:           log,
	})
	if err != nil {
		t.Fatal(err)
	}
	if asr.calls != 0 || sel.chooseCalls != 0 || sel.verifyCalls != 0 {
		t.Fatalf("unexpected work asr=%d choose=%d verify=%d", asr.calls, sel.chooseCalls, sel.verifyCalls)
	}
	if mediaOps.cutCalls != 1 || out.Verified {
		t.Fatalf("cut=%d verified=%v", mediaOps.cutCalls, out.Verified)
	}
	if !strings.Contains(buf.String(), "clip decision") || !strings.Contains(buf.String(), `"path":"timestamp"`) {
		t.Fatalf("missing decision logs: %s", buf.String())
	}
}

func TestQueryClipVerifiesAndRefines(t *testing.T) {
	words := &memWords{words: map[string][]captions.Word{"words-1": sampleWords()}}
	sel := &fakeSelector{
		choice:  summarizer.ClipChoice{First: 1, Last: 1, Reason: "Matches the delayed report."},
		verdict: summarizer.ClipVerdict{Match: true, First: 1, Last: 1, Reason: "The delayed report sentence.", HasRange: true},
	}
	mediaOps := &fakeMedia{origDuration: 10, cutDuration: 2.4}
	asr := &fakeASR{}
	out, err := Run(context.Background(), Request{
		Path:          "episode.wav",
		ContentHash:   "abc",
		TranscriptKey: "words-1",
		Model:         "cohere-nano",
		Query:         "Acme submitted a delayed report",
		SnapToSilence: true,
		Words:         words,
		Clips:         &memClips{},
		Audio:         digest.NewAudioStore(filepath.Join(t.TempDir(), "clips"), 30*time.Minute),
		ASR:           asr,
		Selector:      sel,
		Media:         mediaOps,
	})
	if err != nil {
		t.Fatal(err)
	}
	if asr.calls != 0 || sel.chooseCalls != 1 || sel.verifyCalls != 1 {
		t.Fatalf("calls asr=%d choose=%d verify=%d", asr.calls, sel.chooseCalls, sel.verifyCalls)
	}
	if !out.Verified || !out.CacheHits.Words || out.ClipText == "" {
		t.Fatalf("out=%#v", out)
	}
}

func TestQueryClipRejectsNonMatch(t *testing.T) {
	sel := &fakeSelector{
		choice:  summarizer.ClipChoice{First: 0, Last: 0, Reason: "Guess."},
		verdict: summarizer.ClipVerdict{Match: false, Reason: "Not about that.", HasRange: true},
	}
	_, err := Run(context.Background(), Request{
		Path:          "episode.wav",
		ContentHash:   "abc",
		TranscriptKey: "words-1",
		Query:         "something else entirely about batteries",
		Words:         &memWords{words: map[string][]captions.Word{"words-1": sampleWords()}},
		Clips:         &memClips{},
		Audio:         digest.NewAudioStore(filepath.Join(t.TempDir(), "clips"), 30*time.Minute),
		Selector:      sel,
		Media:         &fakeMedia{origDuration: 10, cutDuration: 1},
	})
	if err == nil || !strings.Contains(err.Error(), "did not match") {
		t.Fatalf("err=%v", err)
	}
}

func TestClipCacheHitAndExpiredAudioRebuild(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	audio := digest.NewAudioStore(filepath.Join(t.TempDir(), "clips"), 30*time.Minute)
	audio.Now = clock
	clips := &memClips{}
	sel := &fakeSelector{
		choice:  summarizer.ClipChoice{First: 1, Last: 1, Reason: "Match."},
		verdict: summarizer.ClipVerdict{Match: true, First: 1, Last: 1, Reason: "Verified.", HasRange: true},
	}
	mediaOps := &fakeMedia{origDuration: 10, cutDuration: 2.4, now: clock}
	req := Request{
		Path:          "episode.wav",
		ContentHash:   "abc",
		TranscriptKey: "words-1",
		Model:         "cohere-nano",
		Query:         "Acme submitted a delayed report",
		SnapToSilence: true,
		Words:         &memWords{words: map[string][]captions.Word{"words-1": sampleWords()}},
		Clips:         clips,
		Audio:         audio,
		Selector:      sel,
		Media:         mediaOps,
	}
	if _, err := Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	second, err := Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !second.CacheHits.Clip || !second.CacheHits.Audio || sel.chooseCalls != 1 || mediaOps.cutCalls != 1 {
		t.Fatalf("second=%#v choose=%d cut=%d", second.CacheHits, sel.chooseCalls, mediaOps.cutCalls)
	}

	now = now.Add(31 * time.Minute)
	third, err := Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !third.CacheHits.Clip || third.CacheHits.Audio || sel.chooseCalls != 1 || sel.verifyCalls != 1 || mediaOps.cutCalls != 2 {
		t.Fatalf("rebuild hits=%#v choose=%d verify=%d cut=%d", third.CacheHits, sel.chooseCalls, sel.verifyCalls, mediaOps.cutCalls)
	}
}

func TestSilenceSnapFallbackKeepsWordEdges(t *testing.T) {
	mediaOps := &fakeMedia{origDuration: 10, cutDuration: 2.4, silence: []media.Span{{Start: 9, End: 9.5}}}
	sel := &fakeSelector{
		choice:  summarizer.ClipChoice{First: 1, Last: 1, Reason: "Match."},
		verdict: summarizer.ClipVerdict{Match: true, First: 1, Last: 1, Reason: "Verified.", HasRange: true},
	}
	out, err := Run(context.Background(), Request{
		Path:          "episode.wav",
		ContentHash:   "abc",
		TranscriptKey: "words-1",
		Query:         "Acme submitted a delayed report",
		SnapToSilence: true,
		Words:         &memWords{words: map[string][]captions.Word{"words-1": sampleWords()}},
		Clips:         &memClips{},
		Audio:         digest.NewAudioStore(filepath.Join(t.TempDir(), "clips"), 30*time.Minute),
		Selector:      sel,
		Media:         mediaOps,
	})
	if err != nil {
		t.Fatal(err)
	}
	if mediaOps.lastSpan.Start != 2.0 || mediaOps.lastSpan.End != 4.4 {
		t.Fatalf("span=%#v out=%#v", mediaOps.lastSpan, out)
	}
}

func TestSilenceSnapUsesBoundedWindow(t *testing.T) {
	cases := []struct {
		name      string
		origDur   float64
		start     float64
		end       float64
		wantStart float64
		wantEnd   float64
	}{
		{
			name:      "mid-file bounded window",
			origDur:   3600.0,
			start:     100.0,
			end:       115.0,
			wantStart: 97.0,
			wantEnd:   118.0,
		},
		{
			name:      "clamped to file boundaries",
			origDur:   10.0,
			start:     1.0,
			end:       8.5,
			wantStart: 0.0,
			wantEnd:   10.0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mediaOps := &fakeMedia{origDuration: tc.origDur, cutDuration: tc.end - tc.start}
			start := tc.start
			end := tc.end
			_, err := Run(context.Background(), Request{
				Path:          "episode.wav",
				ContentHash:   "abc",
				StartSeconds:  &start,
				EndSeconds:    &end,
				SnapToSilence: true,
				Clips:         &memClips{},
				Audio:         digest.NewAudioStore(filepath.Join(t.TempDir(), "clips"), 30*time.Minute),
				Media:         mediaOps,
			})
			if err != nil {
				t.Fatal(err)
			}
			if mediaOps.silenceCalls != 1 {
				t.Fatalf("silenceCalls=%d want 1", mediaOps.silenceCalls)
			}
			if mediaOps.silenceStart != tc.wantStart || mediaOps.silenceEnd != tc.wantEnd {
				t.Fatalf("window=[%.3f, %.3f] want [%.3f, %.3f]", mediaOps.silenceStart, mediaOps.silenceEnd, tc.wantStart, tc.wantEnd)
			}
		})
	}
}

func TestClipProgressStages(t *testing.T) {
	type progressEvent struct {
		done, total float64
		message     string
	}

	t.Run("cold query clip", func(t *testing.T) {
		var events []progressEvent
		sel := &fakeSelector{
			choice:  summarizer.ClipChoice{First: 1, Last: 1, Reason: "Match."},
			verdict: summarizer.ClipVerdict{Match: true, First: 1, Last: 1, Reason: "Verified.", HasRange: true},
		}
		_, err := Run(context.Background(), Request{
			Path:          "episode.wav",
			ContentHash:   "abc",
			TranscriptKey: "words-miss",
			Query:         "Acme submitted a delayed report",
			Words:         &memWords{},
			Clips:         &memClips{},
			Audio:         digest.NewAudioStore(filepath.Join(t.TempDir(), "clips"), 30*time.Minute),
			ASR:           &fakeASR{data: &digest.TranscriptData{Words: sampleWords(), DurationSeconds: 10}},
			Selector:      sel,
			Media:         &fakeMedia{origDuration: 10, cutDuration: 2.4},
			Progress: func(done, total float64, message string) {
				events = append(events, progressEvent{done: done, total: total, message: message})
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		want := []progressEvent{
			{0, 5, "resolving clip inputs"},
			{1, 5, "running ASR for word timestamps"},
			{2, 5, "selecting clip range"},
			{3, 5, "verifying clip range"},
			{4, 5, "cutting clip MP3"},
			{5, 5, "clip ready"},
		}
		if len(events) != len(want) {
			t.Fatalf("events=%#v want=%#v", events, want)
		}
		for i := range want {
			if events[i] != want[i] {
				t.Fatalf("event[%d]=%#v want=%#v", i, events[i], want[i])
			}
		}
	})

	t.Run("range clip", func(t *testing.T) {
		var events []progressEvent
		start, end := 1.0, 3.0
		_, err := Run(context.Background(), Request{
			Path:         "episode.wav",
			ContentHash:  "abc",
			StartSeconds: &start,
			EndSeconds:   &end,
			Clips:        &memClips{},
			Audio:        digest.NewAudioStore(filepath.Join(t.TempDir(), "clips"), 30*time.Minute),
			Media:        &fakeMedia{origDuration: 10, cutDuration: 2.0},
			Progress: func(done, total float64, message string) {
				events = append(events, progressEvent{done: done, total: total, message: message})
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		want := []progressEvent{
			{0, 2, "resolving clip inputs"},
			{1, 2, "cutting clip MP3"},
			{2, 2, "clip ready"},
		}
		if len(events) != len(want) {
			t.Fatalf("events=%#v want=%#v", events, want)
		}
		for i := range want {
			if events[i] != want[i] {
				t.Fatalf("event[%d]=%#v want=%#v", i, events[i], want[i])
			}
		}
	})

	t.Run("nil callback safe", func(t *testing.T) {
		start, end := 1.0, 3.0
		_, err := Run(context.Background(), Request{
			Path:         "episode.wav",
			ContentHash:  "abc",
			StartSeconds: &start,
			EndSeconds:   &end,
			Clips:        &memClips{},
			Audio:        digest.NewAudioStore(filepath.Join(t.TempDir(), "clips"), 30*time.Minute),
			Media:        &fakeMedia{origDuration: 10, cutDuration: 2.0},
			Progress:     nil,
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestQueryClipDecisionsAreDebugAndPrivate(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	audioDir := filepath.Join(t.TempDir(), "clips")
	mediaOps := &fakeMedia{origDuration: 10, cutDuration: 2.4, tags: media.Tags{Album: "Example Podcast", Title: "Episode 42"}}
	sel := &fakeSelector{
		choice:  summarizer.ClipChoice{First: 1, Last: 1, Reason: "SECRET-REASON-MARKER"},
		verdict: summarizer.ClipVerdict{Match: true, First: 1, Last: 1, Reason: "SECRET-VERDICT-MARKER", HasRange: true},
	}
	out, err := Run(context.Background(), Request{
		Path:          "episode.wav",
		ContentHash:   "abc",
		TranscriptKey: "words-1",
		Query:         "SECRET-QUERY-MARKER Acme submitted a delayed report",
		PodcastHint:   "Example Podcast",
		EpisodeHint:   "Episode 42",
		Words:         &memWords{words: map[string][]captions.Word{"words-1": sampleWords()}},
		Clips:         &memClips{},
		Audio:         digest.NewAudioStore(audioDir, 30*time.Minute),
		Selector:      sel,
		Media:         mediaOps,
		Log:           log,
		RequestID:     "req-clip-privacy",
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.AudioPath == "" {
		t.Fatal("expected audio path in result (not in logs)")
	}
	got := buf.String()
	if !strings.Contains(got, `"msg":"clip decision"`) || !strings.Contains(got, `"level":"DEBUG"`) {
		t.Fatalf("expected DEBUG clip decision records, got %s", got)
	}
	if strings.Contains(got, `"level":"INFO"`) {
		t.Fatalf("clip decision must not log at Info: %s", got)
	}
	for _, forbidden := range []string{"SECRET-QUERY-MARKER", "SECRET-REASON-MARKER", "SECRET-VERDICT-MARKER", "Acme submitted", "Example Podcast", "Episode 42", out.AudioPath, audioDir, `"text":`, `"reason":`, `"audio_path":`} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("log leaked %q in %s", forbidden, got)
		}
	}
}
