// Package clip extracts one contiguous speech clip from a transcribed recording.
package clip

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/digest"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/media"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/summarizer"
)

const (
	verifyMargin      = 4
	silenceWindowPadS = 3.0
	queryStages       = 5.0
	rangeStages       = 2.0
)

// Progress reports coarse clip stages to the caller (optional).
type Progress func(done, total float64, message string)

// Record is the 30-day cacheable JSON for one clip. Raw audio is never stored.
type Record struct {
	StartSeconds float64 `json:"start_seconds"`
	EndSeconds   float64 `json:"end_seconds"`
	ClipText     string  `json:"clip_text"`
	Reason       string  `json:"reason"`
	Verified     bool    `json:"verified"`
}

// Store persists clip JSON records.
type Store interface {
	GetClip(ctx context.Context, key string) (Record, bool, error)
	PutClip(ctx context.Context, key string, rec Record) error
}

// Selector locates and verifies a clip range with the local model.
type Selector interface {
	ResolveModel(ctx context.Context, override string) (string, error)
	ChooseClipRange(ctx context.Context, model, query string, sentences []summarizer.Sentence, maxDurationS float64, anchorFirst, anchorLast int, hasAnchor bool) (summarizer.ClipChoice, error)
	VerifyClipRange(ctx context.Context, model, query string, sentences []summarizer.Sentence, first, last int) (summarizer.ClipVerdict, error)
}

// MediaOps abstracts probe, silence, and single-span cutting.
type MediaOps interface {
	Probe(ctx context.Context, path string) (*media.Probe, error)
	DetectSilenceRange(ctx context.Context, path string, start, end float64) ([]media.Span, error)
	CutMP3(ctx context.Context, srcPath string, span media.Span, destPath string) error
	ReadTags(ctx context.Context, path string) (media.Tags, error)
}

type defaultMediaOps struct {
	bitrateKbps int
	log         *slog.Logger
}

func (o defaultMediaOps) Probe(ctx context.Context, path string) (*media.Probe, error) {
	return media.ProbeFile(ctx, o.log, path)
}

func (o defaultMediaOps) DetectSilenceRange(ctx context.Context, path string, start, end float64) ([]media.Span, error) {
	return media.DetectSilenceRange(ctx, o.log, path, start, end)
}

func (o defaultMediaOps) CutMP3(ctx context.Context, srcPath string, span media.Span, destPath string) error {
	return media.CutMP3WithBitrate(ctx, o.log, srcPath, span, destPath, o.bitrateKbps)
}

func (o defaultMediaOps) ReadTags(ctx context.Context, path string) (media.Tags, error) {
	return media.ReadTags(ctx, o.log, path)
}

// CacheHits reports which cached artifacts were reused.
type CacheHits struct {
	Words bool `json:"words"`
	Clip  bool `json:"clip"`
	Audio bool `json:"audio"`
}

// Result is returned by the clip MCP tool.
type Result struct {
	AudioPath               string    `json:"audio_path"`
	AudioExpiresAt          string    `json:"audio_expires_at"`
	StartSeconds            float64   `json:"start_seconds"`
	EndSeconds              float64   `json:"end_seconds"`
	DurationSeconds         float64   `json:"duration_seconds"`
	OriginalDurationSeconds float64   `json:"original_duration_seconds"`
	ClipText                string    `json:"clip_text"`
	Reason                  string    `json:"reason"`
	Verified                bool      `json:"verified"`
	ContentHash             string    `json:"content_hash,omitempty"`
	Model                   string    `json:"model"`
	SummarizerModel         string    `json:"summarizer_model,omitempty"`
	CacheHits               CacheHits `json:"cache_hits"`
}

// Request bundles inputs and dependencies for one clip execution.
type Request struct {
	Path                 string
	KnownDurationSeconds float64
	EnsureAudio          func(ctx context.Context) (string, error)
	SourceHint           string
	PodcastSlug          string
	EpisodeSlug          string
	PodcastHint          string
	EpisodeHint          string
	ContentHash          string
	TranscriptKey        string
	Model                string
	Language             string
	TranscriptMode       string
	SummarizerModel      string
	AudioBitrateKbps     int
	Query                string
	StartSeconds         *float64
	EndSeconds           *float64
	MaxDurationS         float64
	PadBeforeS           float64
	PadAfterS            float64
	SnapToSilence        bool
	RequestID            string

	Transcripts digest.TranscriptCache
	Words       captions.WordCache
	Clips       Store
	Audio       *digest.AudioStore
	ASR         digest.ASRSource
	Selector    Selector
	Media       MediaOps
	Log         *slog.Logger
	Progress    Progress
}

// CacheKey hashes the audio identity, settings, selection, and clip options.
func CacheKey(contentHash, model, language, transcriptMode, summarizerModel, selection string, maxDurationS, padBeforeS, padAfterS float64, snap bool) string {
	parts := []string{
		strings.TrimSpace(contentHash),
		strings.TrimSpace(model),
		strings.TrimSpace(language),
		strings.TrimSpace(transcriptMode),
		strings.TrimSpace(summarizerModel),
		selection,
		"clip-tight-v2",
		fmt.Sprintf("%.3f", maxDurationS),
		fmt.Sprintf("%.3f", padBeforeS),
		fmt.Sprintf("%.3f", padAfterS),
		fmt.Sprintf("%t", snap),
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

func (req Request) log() *slog.Logger {
	if req.Log != nil {
		return req.Log
	}
	return slog.Default()
}

func (req Request) decision(stage string, attrs ...any) {
	args := []any{"request_id", req.RequestID, "stage", stage}
	args = append(args, attrs...)
	req.log().Info("clip decision", args...)
}

// NormalizeQuery collapses whitespace and lowercases a query for cache keys.
func NormalizeQuery(q string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(q))), " ")
}

// Run extracts one clip, reusing cached JSON and rebuilding only audio when the MP3 expired.
func Run(ctx context.Context, req Request) (*Result, error) {
	query := strings.TrimSpace(req.Query)
	hasQuery := query != ""
	hasRange := req.StartSeconds != nil || req.EndSeconds != nil
	if hasQuery && hasRange {
		return nil, fmt.Errorf("clip: provide either query or start_seconds and end_seconds")
	}
	if !hasQuery && !hasRange {
		return nil, fmt.Errorf("clip: provide query or start_seconds and end_seconds")
	}
	if hasRange && (req.StartSeconds == nil || req.EndSeconds == nil) {
		return nil, fmt.Errorf("clip: start_seconds and end_seconds are both required")
	}
	if req.Audio == nil {
		return nil, fmt.Errorf("clip: missing audio store")
	}
	if hasQuery && req.Selector == nil {
		return nil, fmt.Errorf("clip: missing selector")
	}
	ops := req.Media
	if ops == nil {
		ops = defaultMediaOps{bitrateKbps: req.AudioBitrateKbps, log: req.log()}
	}
	_, _ = req.Audio.CleanupExpired()

	report := func(done, total float64, message string) {
		if req.Progress != nil {
			req.Progress(done, total, message)
		}
	}
	totalStages := rangeStages
	if hasQuery {
		totalStages = queryStages
	}

	pathName := "timestamp"
	if hasQuery {
		pathName = "query"
	}
	req.decision("select_path", "path", pathName, "snap_to_silence", req.SnapToSilence, "pad_before_s", req.PadBeforeS, "pad_after_s", req.PadAfterS)
	report(0, totalStages, "resolving clip inputs")

	sumModel := ""
	if hasQuery {
		resolved, err := req.Selector.ResolveModel(ctx, req.SummarizerModel)
		if err != nil {
			return nil, err
		}
		sumModel = resolved
		req.decision("summarizer_model", "summarizer_model", sumModel)
	}

	selection := ""
	if hasQuery {
		selection = "query:" + NormalizeQuery(query)
	} else {
		selection = fmt.Sprintf("range:%.3f-%.3f", *req.StartSeconds, *req.EndSeconds)
	}
	audioSrcPath := strings.TrimSpace(req.Path)
	ensureAudioPath := func(ctx context.Context) (string, error) {
		if audioSrcPath != "" {
			return audioSrcPath, nil
		}
		if req.EnsureAudio == nil {
			return "", fmt.Errorf("clip: missing audio source")
		}
		p, aerr := req.EnsureAudio(ctx)
		if aerr != nil {
			return "", aerr
		}
		audioSrcPath = p
		return audioSrcPath, nil
	}

	clipKey := CacheKey(req.ContentHash, req.Model, req.Language, req.TranscriptMode, sumModel, selection, req.MaxDurationS, req.PadBeforeS, req.PadAfterS, req.SnapToSilence)
	podcastSlug := strings.TrimSpace(req.PodcastSlug)
	episodeSlug := strings.TrimSpace(req.EpisodeSlug)
	if podcastSlug == "" || episodeSlug == "" {
		tags := media.Tags{}
		if srcPath, aerr := ensureAudioPath(ctx); aerr == nil {
			if read, err := ops.ReadTags(ctx, srcPath); err == nil {
				tags = read
			}
		}
		resolvedNames := ResolveEpisodeNames(tags, req.SourceHint, req.PodcastHint, req.EpisodeHint)
		if podcastSlug == "" {
			podcastSlug = resolvedNames.PodcastSlug
		}
		if episodeSlug == "" {
			episodeSlug = resolvedNames.EpisodeSlug
		}
	}

	var rec Record
	var hits CacheHits
	if req.Clips != nil && req.ContentHash != "" {
		if cached, ok, err := req.Clips.GetClip(ctx, clipKey); err == nil && ok {
			rec = cached
			hits.Clip = true
			req.decision("cache", "clip_cache", "hit", "start_seconds", rec.StartSeconds, "end_seconds", rec.EndSeconds, "verified", rec.Verified)
		}
	}
	if !hits.Clip {
		req.decision("cache", "clip_cache", "miss")
	}

	origDur := req.KnownDurationSeconds
	if !hits.Clip && origDur <= 0 {
		if srcPath, aerr := ensureAudioPath(ctx); aerr == nil {
			if p, err := ops.Probe(ctx, srcPath); err == nil && p != nil {
				origDur = p.DurationS
			}
		}
	}

	var words []captions.Word
	if req.Words != nil && req.TranscriptKey != "" {
		if cached, ok, err := req.Words.GetWords(ctx, req.TranscriptKey); err == nil && ok && len(cached) > 0 {
			words = cached
			hits.Words = true
			req.decision("words", "words_cache", "hit", "word_count", len(words))
		}
	}

	if !hits.Clip {
		var err error
		if hasQuery {
			rec, err = resolveQuery(ctx, req, ops, ensureAudioPath, query, words, &origDur, sumModel, report)
		} else {
			rec, err = resolveRange(ctx, req, ops, ensureAudioPath, words, origDur)
		}
		if err != nil {
			req.decision("reject", "err", err.Error())
			return nil, err
		}
		if req.Clips != nil && req.ContentHash != "" {
			_ = req.Clips.PutClip(ctx, clipKey, rec)
			req.decision("cache_write", "start_seconds", rec.StartSeconds, "end_seconds", rec.EndSeconds, "verified", rec.Verified)
		}
	}

	names := NameClip(podcastSlug, episodeSlug, rec.ClipText, query, rec.StartSeconds, rec.EndSeconds, clipKey)
	dest := filepath.Join(req.Audio.Dir, names.RelativePath())
	req.decision("audio_name", "podcast", names.Podcast, "episode", names.Episode, "filename", names.Filename)
	audioPath, expiresAt, audioHit := req.Audio.LookupPath(dest)
	if audioHit {
		hits.Audio = true
		req.decision("audio", "audio_cache", "hit", "audio_path", audioPath)
	} else {
		req.decision("audio", "audio_cache", "miss", "rebuild", hits.Clip, "start_seconds", rec.StartSeconds, "end_seconds", rec.EndSeconds)
		srcPath, aerr := ensureAudioPath(ctx)
		if aerr != nil {
			return nil, aerr
		}
		report(totalStages-1, totalStages, "cutting clip MP3")
		if err := ops.CutMP3(ctx, srcPath, media.Span{Start: rec.StartSeconds, End: rec.EndSeconds}, dest); err != nil {
			return nil, err
		}
		audioPath = dest
		expiresAt = req.Audio.ExpiresAt(dest)
		req.decision("audio", "audio_cache", "wrote", "audio_path", audioPath)
		report(totalStages, totalStages, "clip ready")
	}

	dur := rec.EndSeconds - rec.StartSeconds
	if p, err := ops.Probe(ctx, audioPath); err == nil && p != nil && p.DurationS > 0 {
		dur = p.DurationS
	}
	if origDur <= 0 {
		origDur = rec.EndSeconds
	}

	return &Result{
		AudioPath:               audioPath,
		AudioExpiresAt:          expiresAt.UTC().Format(time.RFC3339),
		StartSeconds:            round2(rec.StartSeconds),
		EndSeconds:              round2(rec.EndSeconds),
		DurationSeconds:         round2(dur),
		OriginalDurationSeconds: round2(origDur),
		ClipText:                rec.ClipText,
		Reason:                  rec.Reason,
		Verified:                rec.Verified,
		ContentHash:             req.ContentHash,
		Model:                   req.Model,
		SummarizerModel:         sumModel,
		CacheHits:               hits,
	}, nil
}

func resolveRange(ctx context.Context, req Request, ops MediaOps, ensureAudio func(context.Context) (string, error), words []captions.Word, origDur float64) (Record, error) {
	start := *req.StartSeconds
	end := *req.EndSeconds
	if start < 0 || end <= start {
		return Record{}, fmt.Errorf("clip: invalid range")
	}
	if origDur > 0 && start >= origDur {
		return Record{}, fmt.Errorf("clip: start_seconds is past the end of the audio")
	}
	if origDur > 0 && end > origDur {
		req.decision("range", "action", "clamp_end", "requested_end", end, "duration", origDur)
		end = origDur
	}
	req.decision("range", "requested_start", start, "requested_end", end)
	start, end = snapAndPad(ctx, req, ops, ensureAudio, start, end, origDur)
	text := ""
	if len(words) > 0 {
		text = digest.KeptText(words, []digest.KeepRange{{Start: start, End: end}})
		req.decision("clip_text", "source", "cached_words", "chars", len(text))
	} else {
		req.decision("clip_text", "source", "none", "reason", "word timestamps not cached")
	}
	return Record{StartSeconds: start, EndSeconds: end, ClipText: text, Reason: "explicit timestamps", Verified: false}, nil
}

func resolveQuery(ctx context.Context, req Request, ops MediaOps, ensureAudio func(context.Context) (string, error), query string, words []captions.Word, origDur *float64, sumModel string, report func(done, total float64, message string)) (Record, error) {
	if len(words) == 0 {
		if req.ASR == nil {
			return Record{}, fmt.Errorf("clip: missing ASR source")
		}
		req.decision("words", "words_cache", "miss", "action", "transcribe_verbose")
		report(1, queryStages, "running ASR for word timestamps")
		srcPath, err := ensureAudio(ctx)
		if err != nil {
			return Record{}, err
		}
		verbose, err := req.ASR.TranscribeVerbose(ctx, srcPath, req.Model, req.Language, req.TranscriptMode)
		if err != nil {
			return Record{}, err
		}
		words = verbose.Words
		if len(words) == 0 {
			return Record{}, fmt.Errorf("clip: ASR returned no word timestamps")
		}
		if req.Words != nil && req.TranscriptKey != "" {
			_ = req.Words.PutWords(ctx, req.TranscriptKey, words)
		}
		if *origDur <= 0 && verbose.DurationSeconds > 0 {
			*origDur = verbose.DurationSeconds
		}
		text := strings.TrimSpace(verbose.Text)
		if text == "" {
			text = digest.JoinWords(words)
		}
		if req.Transcripts != nil && req.TranscriptKey != "" && text != "" {
			_ = req.Transcripts.PutTranscript(ctx, req.TranscriptKey, text, *origDur, verbose.Language)
		}
		req.decision("words", "words_cache", "stored", "word_count", len(words))
	}

	sents := digest.BuildSentences(words)
	if len(sents) == 0 {
		return Record{}, fmt.Errorf("clip: no sentences available from word timestamps")
	}
	req.decision("sentences", "sentence_count", len(sents), "word_count", len(words))

	anchorFirst, anchorLast, hasAnchor := AnchorQuote(query, sents)
	if hasAnchor {
		req.decision("anchor", "matched", true, "first", anchorFirst, "last", anchorLast, "text", sentenceSpanText(sents, anchorFirst, anchorLast))
	} else {
		req.decision("anchor", "matched", false)
	}

	report(2, queryStages, "selecting clip range")
	choice, err := req.Selector.ChooseClipRange(ctx, sumModel, query, sents, req.MaxDurationS, anchorFirst, anchorLast, hasAnchor)
	if err != nil {
		return Record{}, err
	}
	first := clampInt(choice.First, 0, len(sents)-1)
	last := clampInt(choice.Last, 0, len(sents)-1)
	if last < first {
		first, last = last, first
	}
	req.decision("choose", "first", first, "last", last, "reason", choice.Reason, "start_seconds", sents[first].Start, "end_seconds", sents[last].End, "text", sentenceSpanText(sents, first, last))

	winFirst := clampInt(first-verifyMargin, 0, len(sents)-1)
	winLast := clampInt(last+verifyMargin, 0, len(sents)-1)
	window := sents[winFirst : winLast+1]
	req.decision("verify_window", "first", winFirst, "last", winLast, "margin", verifyMargin)

	report(3, queryStages, "verifying clip range")
	verdict, err := req.Selector.VerifyClipRange(ctx, sumModel, query, window, first, last)
	if err != nil {
		return Record{}, err
	}
	if !verdict.Match {
		req.decision("verify", "match", false, "reason", verdict.Reason, "first", first, "last", last)
		return Record{}, fmt.Errorf("clip: candidate did not match the query")
	}
	if verdict.HasRange {
		nf := clampInt(verdict.First, winFirst, winLast)
		nl := clampInt(verdict.Last, winFirst, winLast)
		if nl < nf {
			nf, nl = nl, nf
		}
		req.decision("verify", "match", true, "refined", nf != first || nl != last, "first", nf, "last", nl, "reason", verdict.Reason)
		first, last = nf, nl
	} else {
		req.decision("verify", "match", true, "refined", false, "first", first, "last", last, "reason", verdict.Reason)
	}

	if req.MaxDurationS > 0 {
		span := sents[last].End - sents[first].Start
		if span > req.MaxDurationS {
			req.decision("duration_cap", "soft_cap_s", req.MaxDurationS, "selected_s", round2(span), "action", "keep_verified_range")
		} else {
			req.decision("duration_cap", "soft_cap_s", req.MaxDurationS, "selected_s", round2(span), "action", "within_cap")
		}
	}

	start, end := snapAndPad(ctx, req, ops, ensureAudio, sents[first].Start, sents[last].End, *origDur)
	text := digest.KeptText(words, []digest.KeepRange{{Start: start, End: end}})
	reason := strings.TrimSpace(verdict.Reason)
	if reason == "" {
		reason = strings.TrimSpace(choice.Reason)
	}
	req.decision("final", "first", first, "last", last, "start_seconds", start, "end_seconds", end, "reason", reason)
	return Record{StartSeconds: start, EndSeconds: end, ClipText: text, Reason: reason, Verified: true}, nil
}

func snapAndPad(ctx context.Context, req Request, ops MediaOps, ensureAudio func(context.Context) (string, error), start, end, duration float64) (float64, float64) {
	beforeStart, beforeEnd := start, end
	if req.SnapToSilence {
		srcPath, aerr := ensureAudio(ctx)
		winStart := max(0.0, start-silenceWindowPadS)
		winEnd := end + silenceWindowPadS
		if duration > 0 && winEnd > duration {
			winEnd = duration
		}
		if aerr != nil {
			req.decision("silence", "available", false, "fallback", "word_or_requested_edges", "err", aerr.Error())
		} else if silence, err := ops.DetectSilenceRange(ctx, srcPath, winStart, winEnd); err != nil {
			req.decision("silence", "available", false, "fallback", "word_or_requested_edges", "err", err.Error(), "window_start", roundMillis(winStart), "window_end", roundMillis(winEnd))
		} else {
			snapped := media.SnapSpan(start, end, silence, duration)
			req.decision("silence", "available", true, "windows", len(silence), "window_start", roundMillis(winStart), "window_end", roundMillis(winEnd), "before_start", beforeStart, "before_end", beforeEnd, "after_start", snapped.Start, "after_end", snapped.End, "snapped", snapped.Start != beforeStart || snapped.End != beforeEnd)
			start, end = snapped.Start, snapped.End
		}
	} else {
		req.decision("silence", "skipped", true)
	}
	if req.PadBeforeS > 0 || req.PadAfterS > 0 {
		start -= req.PadBeforeS
		end += req.PadAfterS
		req.decision("pad", "pad_before_s", req.PadBeforeS, "pad_after_s", req.PadAfterS)
	}
	if start < 0 {
		start = 0
	}
	if duration > 0 && end > duration {
		end = duration
	}
	if end <= start {
		start, end = beforeStart, beforeEnd
		req.decision("bounds", "action", "revert_invalid_span", "start_seconds", start, "end_seconds", end)
	}
	return roundMillis(start), roundMillis(end)
}

// AnchorQuote finds a contiguous sentence span that contains the query text.
func AnchorQuote(query string, sents []summarizer.Sentence) (int, int, bool) {
	nq := normalizeMatch(query)
	if len(nq) < 12 || len(sents) == 0 {
		return 0, 0, false
	}
	bestFirst, bestLast, bestWidth := 0, 0, 0
	found := false
	for i := range sents {
		var b strings.Builder
		for j := i; j < len(sents) && j < i+8; j++ {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(normalizeMatch(sents[j].Text))
			joined := b.String()
			if strings.Contains(joined, nq) {
				width := j - i
				if !found || width < bestWidth {
					bestFirst, bestLast, bestWidth = sents[i].Index, sents[j].Index, width
					found = true
				}
				break
			}
			if len(joined) > len(nq)+80 {
				break
			}
		}
	}
	return bestFirst, bestLast, found
}

func normalizeMatch(s string) string {
	var b strings.Builder
	prevSpace := false
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			prevSpace = false
			continue
		}
		if !prevSpace {
			b.WriteByte(' ')
			prevSpace = true
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func sentenceSpanText(sents []summarizer.Sentence, first, last int) string {
	if first < 0 || last >= len(sents) || last < first {
		return ""
	}
	parts := make([]string, 0, last-first+1)
	for i := first; i <= last; i++ {
		parts = append(parts, sents[i].Text)
	}
	text := strings.Join(parts, " ")
	if len(text) > 240 {
		return text[:240]
	}
	return text
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func roundMillis(v float64) float64 {
	return math.Round(v*1000) / 1000
}
