package digest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/logging"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/media"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/summarizer"
)

// KeepRange is one kept segment on the original audio timeline in seconds.
type KeepRange struct {
	Start  float64 `json:"start"`
	End    float64 `json:"end"`
	Reason string  `json:"reason,omitempty"`
}

// Record holds the 30-day cacheable JSON parts of a digest.
// Raw audio bytes are never stored here.
type Record struct {
	FullSummary        string      `json:"full_summary"`
	AbbreviatedSummary string      `json:"abbreviated_summary"`
	KeepRanges         []KeepRange `json:"keep_ranges"`
}

// Complete reports whether all JSON artifacts are populated.
func (r Record) Complete() bool {
	return strings.TrimSpace(r.FullSummary) != "" &&
		strings.TrimSpace(r.AbbreviatedSummary) != "" &&
		len(r.KeepRanges) > 0
}

// Store is the persistence port for digest JSON records (30-day TTL).
type Store interface {
	GetDigest(ctx context.Context, key string) (Record, bool, error)
	PutDigest(ctx context.Context, key string, rec Record) error
}

// LatestByHashStore is an optional Store extension that returns the newest
// complete cached digest for a content hash, enabling offline cache reads when
// the summarizer model cannot be probed.
type LatestByHashStore interface {
	GetLatestDigestByHash(ctx context.Context, contentHash string) (key string, rec Record, ok bool, err error)
}

// TranscriptCache reads and writes cached plain transcripts.
type TranscriptCache interface {
	GetTranscript(ctx context.Context, key string) (text string, durationS float64, ok bool, err error)
	PutTranscript(ctx context.Context, key, text string, durationS float64, language string) error
}

// TranscriptData is the combined output of a verbose ASR call.
type TranscriptData struct {
	Text            string
	DurationSeconds float64
	Language        string
	Words           []captions.Word
}

// ASRSource fetches verbose transcript text and word timestamps.
type ASRSource interface {
	TranscribeVerbose(ctx context.Context, path, model, language, transcriptMode string) (*TranscriptData, error)
}

// Summarizer is the LLM port used by digest.
type Summarizer interface {
	ResolveModel(ctx context.Context, override string) (string, error)
	FullSummary(ctx context.Context, model, transcript string) (string, error)
	ChooseKeepRanges(ctx context.Context, model, fullSummary string, sentences []summarizer.Sentence) ([]summarizer.KeepSelection, error)
	AbbreviatedSummary(ctx context.Context, model, keptText string) (string, error)
}

// MediaOps abstracts ffprobe/ffmpeg operations for unit testing.
type MediaOps interface {
	Probe(ctx context.Context, path string) (*media.Probe, error)
	DetectSilence(ctx context.Context, path string) ([]media.Span, error)
	CutAndJoinMP3(ctx context.Context, srcPath string, keeps []media.Span, destPath string) error
}

type defaultMediaOps struct {
	bitrateKbps int
	log         *slog.Logger
}

func (o defaultMediaOps) Probe(ctx context.Context, path string) (*media.Probe, error) {
	return media.ProbeFile(ctx, o.log, path)
}

func (o defaultMediaOps) DetectSilence(ctx context.Context, path string) ([]media.Span, error) {
	return media.DetectSilence(ctx, o.log, path)
}

func (o defaultMediaOps) CutAndJoinMP3(ctx context.Context, srcPath string, keeps []media.Span, destPath string) error {
	return media.CutAndJoinMP3WithBitrate(ctx, o.log, srcPath, keeps, destPath, o.bitrateKbps)
}

// CacheHits reports which cached artifacts were reused on this request.
type CacheHits struct {
	Transcript         bool `json:"transcript"`
	Words              bool `json:"words"`
	FullSummary        bool `json:"full_summary"`
	KeepRanges         bool `json:"keep_ranges"`
	AbbreviatedSummary bool `json:"abbreviated_summary"`
	Audio              bool `json:"audio"`
}

// StageTimings captures wall-clock durations (ms) for digest pipeline stages.
type StageTimings struct {
	ASRMs         int64
	FullSummaryMs int64
	KeepRangesMs  int64
	SilenceMs     int64
	AudioCutMs    int64
	AbbrevMs      int64
}

// Result is returned by the digest MCP tool.
type Result struct {
	FullSummary                string       `json:"full_summary"`
	AbbreviatedSummary         string       `json:"abbreviated_summary"`
	AudioPath                  string       `json:"audio_path"`
	AudioExpiresAt             string       `json:"audio_expires_at"`
	OriginalDurationSeconds    float64      `json:"original_duration_seconds"`
	AbbreviatedDurationSeconds float64      `json:"abbreviated_duration_seconds"`
	RemovedDurationSeconds     float64      `json:"removed_duration_seconds"`
	KeepRanges                 []KeepRange  `json:"keep_ranges"`
	ContentHash                string       `json:"content_hash,omitempty"`
	Model                      string       `json:"model"`
	SummarizerModel            string       `json:"summarizer_model"`
	CacheHits                  CacheHits    `json:"cache_hits"`
	Timings                    StageTimings `json:"-"`
}

// Progress reports coarse digest stages to the MCP client (optional).
type Progress func(done, total float64, message string)

// Request bundles inputs and dependencies for one digest execution.
type Request struct {
	Path                 string
	KnownDurationSeconds float64
	EnsureAudio          func(ctx context.Context) (string, error)
	ContentHash          string
	TranscriptKey        string
	Model                string
	Language             string
	TranscriptMode       string
	SummarizerModel      string
	AudioBitrateKbps     int

	Transcripts TranscriptCache
	Words       captions.WordCache
	Digests     Store
	Audio       *AudioStore
	ASR         ASRSource
	Summarizer  Summarizer
	Media       MediaOps
	Progress    Progress
	Log         *slog.Logger
	RequestID   string
}

func (req Request) log() *slog.Logger {
	if req.Log != nil {
		return req.Log
	}
	return slog.Default()
}

// CacheKey builds the digest cache key from audio content hash and settings that change the result.
func CacheKey(contentHash, model, language, transcriptMode, summarizerModel string) string {
	parts := []string{
		strings.TrimSpace(contentHash),
		strings.TrimSpace(model),
		strings.TrimSpace(language),
		strings.TrimSpace(transcriptMode),
		strings.TrimSpace(summarizerModel),
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// Run executes the digest pipeline with full cache reuse and 30-minute MP3 rebuilds.
func Run(ctx context.Context, req Request) (*Result, error) {
	start := time.Now()
	if req.Summarizer == nil {
		return nil, fmt.Errorf("digest: missing summarizer")
	}
	if req.ASR == nil {
		return nil, fmt.Errorf("digest: missing ASR source")
	}
	if req.Audio == nil {
		return nil, fmt.Errorf("digest: missing audio store")
	}
	ops := req.Media
	if ops == nil {
		ops = defaultMediaOps{bitrateKbps: req.AudioBitrateKbps, log: req.log()}
	}

	const digestStages = 5.0
	report := func(done float64, message string) {
		if req.Progress != nil {
			req.Progress(done, digestStages, message)
		}
	}

	// Best-effort sweep of expired short-lived MP3s.
	_, _ = req.Audio.CleanupExpired()
	report(0, "resolving digest inputs")

	var rec Record
	var hits CacheHits
	var digestKey string
	sumModel, err := req.Summarizer.ResolveModel(ctx, req.SummarizerModel)
	if err != nil {
		if strings.TrimSpace(req.SummarizerModel) == "" && req.ContentHash != "" {
			if lbh, ok := req.Digests.(LatestByHashStore); ok {
				if cachedKey, cachedRec, found, lerr := lbh.GetLatestDigestByHash(ctx, req.ContentHash); lerr == nil && found && cachedRec.Complete() {
					digestKey = cachedKey
					rec = cachedRec
					hits.FullSummary = true
					hits.KeepRanges = true
					hits.AbbreviatedSummary = true
					sumModel = "cached"
					err = nil
					req.log().Warn("digest using cached record after summarizer model resolve failed",
						"request_id", req.RequestID,
						"content_hash", logging.ShortHash(req.ContentHash),
					)
				}
			}
		}
		if err != nil {
			return nil, err
		}
	} else {
		digestKey = CacheKey(req.ContentHash, req.Model, req.Language, req.TranscriptMode, sumModel)
		if req.Digests != nil && req.ContentHash != "" {
			if cached, ok, gerr := req.Digests.GetDigest(ctx, digestKey); gerr == nil && ok {
				rec = cached
				hits.FullSummary = strings.TrimSpace(rec.FullSummary) != ""
				hits.KeepRanges = len(rec.KeepRanges) > 0
				hits.AbbreviatedSummary = strings.TrimSpace(rec.AbbreviatedSummary) != ""
			} else if strings.TrimSpace(req.SummarizerModel) == "" {
				// No explicit model requested: treat digest cache as a slot so
				// swapping/renaming the default summarizer model doesn't miss
				// complete digests that lookup reports as has_digest=true.
				if lbh, ok := req.Digests.(LatestByHashStore); ok {
					if cachedKey, cachedRec, found, lerr := lbh.GetLatestDigestByHash(ctx, req.ContentHash); lerr == nil && found && cachedRec.Complete() {
						digestKey = cachedKey
						rec = cachedRec
						hits.FullSummary = true
						hits.KeepRanges = true
						hits.AbbreviatedSummary = true
						sumModel = "cached"
						req.log().Info("digest reused cached record across summarizer model",
							"request_id", req.RequestID,
							"content_hash", logging.ShortHash(req.ContentHash),
						)
					}
				}
			}
		}
	}

	var timings StageTimings
	var transcriptText string
	origDur := req.KnownDurationSeconds
	var words []captions.Word
	audioSrcPath := strings.TrimSpace(req.Path)
	var audioMu sync.Mutex
	ensureAudioPath := func(ctx context.Context) (string, error) {
		audioMu.Lock()
		defer audioMu.Unlock()
		if audioSrcPath != "" {
			return audioSrcPath, nil
		}
		if req.EnsureAudio == nil {
			return "", fmt.Errorf("digest: missing audio source")
		}
		p, aerr := req.EnsureAudio(ctx)
		if aerr != nil {
			return "", aerr
		}
		audioSrcPath = p
		return audioSrcPath, nil
	}

	// Reuse cached transcript metadata if present.
	if req.Transcripts != nil && req.TranscriptKey != "" {
		if text, dur, ok, gerr := req.Transcripts.GetTranscript(ctx, req.TranscriptKey); gerr == nil && ok {
			transcriptText = text
			if dur > 0 {
				origDur = dur
			}
			hits.Transcript = true
		}
	}

	// Only load or fetch word timestamps and transcript text when some JSON artifact is missing.
	if !rec.Complete() {
		if req.Words != nil && req.TranscriptKey != "" {
			if cachedWords, ok, gerr := req.Words.GetWords(ctx, req.TranscriptKey); gerr == nil && ok && len(cachedWords) > 0 {
				words = cachedWords
				hits.Words = true
			}
		}

		needWords := len(words) == 0 && (!hits.KeepRanges || !hits.AbbreviatedSummary)
		needTranscript := strings.TrimSpace(transcriptText) == "" && !hits.FullSummary

		if needWords || (needTranscript && len(words) == 0) {
			report(1, "running ASR for transcript and word timestamps")
			srcPath, aerr := ensureAudioPath(ctx)
			if aerr != nil {
				return nil, aerr
			}
			asrStart := time.Now()
			verbose, err := req.ASR.TranscribeVerbose(ctx, srcPath, req.Model, req.Language, req.TranscriptMode)
			timings.ASRMs = time.Since(asrStart).Milliseconds()
			if err != nil {
				return nil, err
			}
			words = verbose.Words
			if len(words) == 0 {
				return nil, fmt.Errorf("digest: ASR returned no word timestamps")
			}
			if req.Words != nil && req.TranscriptKey != "" {
				_ = req.Words.PutWords(ctx, req.TranscriptKey, words)
			}
			if origDur <= 0 && verbose.DurationSeconds > 0 {
				origDur = verbose.DurationSeconds
			}
			if strings.TrimSpace(transcriptText) == "" {
				transcriptText = strings.TrimSpace(verbose.Text)
				if transcriptText == "" {
					transcriptText = JoinWords(words)
				}
				if req.Transcripts != nil && req.TranscriptKey != "" && transcriptText != "" {
					_ = req.Transcripts.PutTranscript(ctx, req.TranscriptKey, transcriptText, origDur, verbose.Language)
				}
			}
		} else if needTranscript && len(words) > 0 {
			transcriptText = JoinWords(words)
			if origDur <= 0 {
				origDur = words[len(words)-1].End
			}
			if origDur <= 0 {
				if srcPath, aerr := ensureAudioPath(ctx); aerr == nil {
					if p, perr := ops.Probe(ctx, srcPath); perr == nil && p != nil {
						origDur = p.DurationS
					}
				}
			}
			if req.Transcripts != nil && req.TranscriptKey != "" && transcriptText != "" {
				_ = req.Transcripts.PutTranscript(ctx, req.TranscriptKey, transcriptText, origDur, req.Language)
			}
		}
	}

	if origDur <= 0 && len(words) > 0 {
		origDur = words[len(words)-1].End
	}
	if origDur <= 0 {
		if srcPath, aerr := ensureAudioPath(ctx); aerr == nil {
			if p, perr := ops.Probe(ctx, srcPath); perr == nil && p != nil && p.DurationS > 0 {
				origDur = p.DurationS
			}
		}
	}

	saveRecord := func() {
		if req.Digests != nil && req.ContentHash != "" {
			_ = req.Digests.PutDigest(ctx, digestKey, rec)
		}
	}

	// Start silence detection concurrently with FullSummary + ChooseKeepRanges when
	// the audio file is already local and keep ranges still need to be resolved.
	type silenceResult struct {
		spans []media.Span
		ms    int64
	}
	var silenceCh chan silenceResult
	var silCtx context.Context
	var cancelSilence context.CancelFunc
	var silenceWG sync.WaitGroup
	audioMu.Lock()
	localAudioPath := audioSrcPath
	audioMu.Unlock()
	if !hits.KeepRanges && localAudioPath != "" {
		silCtx, cancelSilence = context.WithCancel(ctx)
		defer func() {
			cancelSilence()
			silenceWG.Wait()
		}()
		silenceCh = make(chan silenceResult, 1)
		silenceWG.Add(1)
		go func(p string) {
			defer silenceWG.Done()
			sStart := time.Now()
			spans, _ := ops.DetectSilence(silCtx, p)
			silenceCh <- silenceResult{spans: spans, ms: time.Since(sStart).Milliseconds()}
		}(localAudioPath)
	}

	// Step 5: Full summary of original transcript (unless cached).
	if !hits.FullSummary {
		if strings.TrimSpace(transcriptText) == "" {
			return nil, fmt.Errorf("digest: empty transcript")
		}
		report(2, "summarizing full transcript")
		fsStart := time.Now()
		summary, err := req.Summarizer.FullSummary(ctx, sumModel, transcriptText)
		timings.FullSummaryMs = time.Since(fsStart).Milliseconds()
		if err != nil {
			return nil, err
		}
		rec.FullSummary = strings.TrimSpace(summary)
		saveRecord()
	}

	// Step 6 & 7: Timed keep ranges + silence snapping (unless cached).
	if !hits.KeepRanges {
		report(3, "selecting keep ranges")
		sents := BuildSentences(words)
		if len(sents) == 0 {
			return nil, fmt.Errorf("digest: no sentences available from word timestamps")
		}
		krStart := time.Now()
		selections, err := req.Summarizer.ChooseKeepRanges(ctx, sumModel, rec.FullSummary, sents)
		timings.KeepRangesMs = time.Since(krStart).Milliseconds()
		if err != nil {
			return nil, err
		}
		// Silence detection is best-effort; fallback to word-time edges when unavailable.
		var silence []media.Span
		if silenceCh != nil {
			res := <-silenceCh
			silence = res.spans
			timings.SilenceMs = res.ms
		} else if srcPath, aerr := ensureAudioPath(ctx); aerr == nil {
			sStart := time.Now()
			silence, _ = ops.DetectSilence(ctx, srcPath)
			timings.SilenceMs = time.Since(sStart).Milliseconds()
		}
		keeps := ResolveKeepRanges(selections, sents, silence, origDur)
		if len(keeps) == 0 {
			return nil, fmt.Errorf("digest: no valid keep ranges selected")
		}
		rec.KeepRanges = keeps
		saveRecord()
	}

	// Step 8 & 9: Short-lived MP3 lookup/cut-and-join and abbreviated summary (parallel when both miss).
	audioPath, expiresAt, audioHit := req.Audio.Lookup(digestKey)
	if audioHit {
		hits.Audio = true
	}

	abbrevDur := sumKeepDuration(rec.KeepRanges)
	var probedDur float64

	switch {
	case !audioHit && !hits.AbbreviatedSummary:
		kept := KeptText(words, rec.KeepRanges)
		if strings.TrimSpace(kept) == "" {
			kept = transcriptText
		}
		report(4, "cutting abbreviated MP3 and writing abbreviated summary")
		g, gctx := errgroup.WithContext(ctx)
		var cutPath string
		var cutExpires time.Time
		var cutMS int64
		var shortSummary string
		var abbrevMS int64

		g.Go(func() error {
			srcPath, aerr := ensureAudioPath(gctx)
			if aerr != nil {
				return aerr
			}
			dest := req.Audio.Path(digestKey)
			cStart := time.Now()
			if err := ops.CutAndJoinMP3(gctx, srcPath, ToMediaSpans(rec.KeepRanges), dest); err != nil {
				return err
			}
			cutMS = time.Since(cStart).Milliseconds()
			cutPath = dest
			cutExpires = req.Audio.ExpiresAt(dest)
			if p, perr := ops.Probe(gctx, dest); perr == nil && p != nil && p.DurationS > 0 {
				probedDur = p.DurationS
			}
			return nil
		})
		g.Go(func() error {
			aStart := time.Now()
			s, err := req.Summarizer.AbbreviatedSummary(gctx, sumModel, kept)
			abbrevMS = time.Since(aStart).Milliseconds()
			if err != nil {
				return err
			}
			shortSummary = strings.TrimSpace(s)
			return nil
		})
		if err := g.Wait(); err != nil {
			return nil, err
		}
		audioPath = cutPath
		expiresAt = cutExpires
		timings.AudioCutMs = cutMS
		timings.AbbrevMs = abbrevMS
		rec.AbbreviatedSummary = shortSummary
		saveRecord()

	case !audioHit:
		report(4, "cutting abbreviated MP3")
		srcPath, aerr := ensureAudioPath(ctx)
		if aerr != nil {
			return nil, aerr
		}
		dest := req.Audio.Path(digestKey)
		cStart := time.Now()
		if err := ops.CutAndJoinMP3(ctx, srcPath, ToMediaSpans(rec.KeepRanges), dest); err != nil {
			return nil, err
		}
		timings.AudioCutMs = time.Since(cStart).Milliseconds()
		audioPath = dest
		expiresAt = req.Audio.ExpiresAt(dest)
		if p, perr := ops.Probe(ctx, audioPath); perr == nil && p != nil && p.DurationS > 0 {
			probedDur = p.DurationS
		}

	case !hits.AbbreviatedSummary:
		report(5, "writing abbreviated summary")
		kept := KeptText(words, rec.KeepRanges)
		if strings.TrimSpace(kept) == "" {
			kept = transcriptText
		}
		aStart := time.Now()
		shortSummary, err := req.Summarizer.AbbreviatedSummary(ctx, sumModel, kept)
		timings.AbbrevMs = time.Since(aStart).Milliseconds()
		if err != nil {
			return nil, err
		}
		rec.AbbreviatedSummary = strings.TrimSpace(shortSummary)
		saveRecord()
		if p, perr := ops.Probe(ctx, audioPath); perr == nil && p != nil && p.DurationS > 0 {
			probedDur = p.DurationS
		}

	default:
		if p, perr := ops.Probe(ctx, audioPath); perr == nil && p != nil && p.DurationS > 0 {
			probedDur = p.DurationS
		}
	}

	if probedDur > 0 {
		abbrevDur = probedDur
	}
	removedDur := origDur - abbrevDur
	if removedDur < 0 {
		removedDur = 0
	}

	req.log().Debug("digest timings",
		"request_id", req.RequestID,
		"asr_ms", timings.ASRMs,
		"full_summary_ms", timings.FullSummaryMs,
		"keep_ranges_ms", timings.KeepRangesMs,
		"silence_ms", timings.SilenceMs,
		"audio_cut_ms", timings.AudioCutMs,
		"abbrev_ms", timings.AbbrevMs,
		"total_ms", time.Since(start).Milliseconds(),
	)
	return &Result{
		FullSummary:                rec.FullSummary,
		AbbreviatedSummary:         rec.AbbreviatedSummary,
		AudioPath:                  audioPath,
		AudioExpiresAt:             expiresAt.UTC().Format(time.RFC3339),
		OriginalDurationSeconds:    round2(origDur),
		AbbreviatedDurationSeconds: round2(abbrevDur),
		RemovedDurationSeconds:     round2(removedDur),
		KeepRanges:                 rec.KeepRanges,
		ContentHash:                req.ContentHash,
		Model:                      req.Model,
		SummarizerModel:            sumModel,
		CacheHits:                  hits,
		Timings:                    timings,
	}, nil
}

// BuildSentences groups timed words into numbered sentences.
func BuildSentences(words []captions.Word) []summarizer.Sentence {
	var out []summarizer.Sentence
	var buf []captions.Word
	flush := func() {
		if len(buf) == 0 {
			return
		}
		out = append(out, summarizer.Sentence{
			Index: len(out),
			Start: buf[0].Start,
			End:   buf[len(buf)-1].End,
			Text:  JoinWords(buf),
		})
		buf = nil
	}
	clean := make([]captions.Word, 0, len(words))
	for _, w := range words {
		tok := strings.TrimSpace(w.Word)
		if tok == "" {
			continue
		}
		w.Word = tok
		clean = append(clean, w)
	}
	for i, w := range clean {
		nextTok := ""
		if i+1 < len(clean) {
			nextTok = clean[i+1].Word
		}
		buf = append(buf, w)
		if isSentenceEnd(w.Word, nextTok) {
			flush()
		}
	}
	flush()
	return out
}

// ResolveKeepRanges maps raw LLM selections to snapped, merged KeepRanges.
func ResolveKeepRanges(selections []summarizer.KeepSelection, sents []summarizer.Sentence, silence []media.Span, duration float64) []KeepRange {
	if len(selections) == 0 || len(sents) == 0 {
		return nil
	}
	resolved := make([]KeepRange, 0, len(selections))
	for _, sel := range selections {
		var first, last int
		if sel.HasIndices {
			first = sel.First
			last = sel.Last
		} else {
			first = nearestSentence(sents, sel.Start, true)
			last = nearestSentence(sents, sel.End, false)
		}
		first = clampInt(first, 0, len(sents)-1)
		last = clampInt(last, 0, len(sents)-1)
		if last < first {
			first, last = last, first
		}
		snapped := media.SnapSpan(sents[first].Start, sents[last].End, silence, duration)
		if snapped.End <= snapped.Start {
			continue
		}
		resolved = append(resolved, KeepRange{
			Start:  snapped.Start,
			End:    snapped.End,
			Reason: strings.TrimSpace(sel.Reason),
		})
	}
	return MergeKeepRanges(resolved, media.DefaultMergeGapS)
}

// MergeKeepRanges sorts and merges overlapping or nearby keep ranges.
func MergeKeepRanges(ranges []KeepRange, gapS float64) []KeepRange {
	valid := make([]KeepRange, 0, len(ranges))
	for _, r := range ranges {
		if r.End > r.Start {
			valid = append(valid, r)
		}
	}
	if len(valid) == 0 {
		return nil
	}
	sort.Slice(valid, func(i, j int) bool {
		if valid[i].Start == valid[j].Start {
			return valid[i].End < valid[j].End
		}
		return valid[i].Start < valid[j].Start
	})
	merged := []KeepRange{valid[0]}
	for _, r := range valid[1:] {
		last := &merged[len(merged)-1]
		if r.Start <= last.End+gapS {
			if r.End > last.End {
				last.End = r.End
			}
			if r.Reason != "" && !strings.Contains(last.Reason, r.Reason) {
				if last.Reason == "" {
					last.Reason = r.Reason
				} else {
					last.Reason = last.Reason + " " + r.Reason
				}
			}
		} else {
			merged = append(merged, r)
		}
	}
	return merged
}

// ToMediaSpans converts KeepRanges into media.Spans for ffmpeg cutting.
func ToMediaSpans(ranges []KeepRange) []media.Span {
	spans := make([]media.Span, 0, len(ranges))
	for _, r := range ranges {
		if r.End > r.Start {
			spans = append(spans, media.Span{Start: r.Start, End: r.End})
		}
	}
	return spans
}

// KeptText returns the space-joined words whose midpoints fall inside keeps.
func KeptText(words []captions.Word, keeps []KeepRange) string {
	var bits []string
	for _, w := range words {
		tok := strings.TrimSpace(w.Word)
		if tok == "" {
			continue
		}
		mid := (w.Start + w.End) / 2
		for _, k := range keeps {
			if mid >= k.Start && mid <= k.End {
				bits = append(bits, tok)
				break
			}
		}
	}
	return strings.Join(bits, " ")
}

// JoinWords joins timed words with single spaces.
func JoinWords(words []captions.Word) string {
	parts := make([]string, 0, len(words))
	for _, w := range words {
		if tok := strings.TrimSpace(w.Word); tok != "" {
			parts = append(parts, tok)
		}
	}
	return strings.Join(parts, " ")
}

func nearestSentence(sents []summarizer.Sentence, t float64, useStart bool) int {
	best := 0
	bestD := math.MaxFloat64
	for i, s := range sents {
		ref := s.End
		if useStart {
			ref = s.Start
		}
		if d := math.Abs(ref - t); d < bestD {
			best = i
			bestD = d
		}
	}
	return best
}

var prefixAbbreviations = map[string]struct{}{
	"mr.": {}, "mrs.": {}, "ms.": {}, "dr.": {}, "prof.": {}, "rev.": {}, "fr.": {}, "st.": {},
	"gen.": {}, "col.": {}, "lt.": {}, "sgt.": {}, "capt.": {}, "maj.": {}, "gov.": {}, "sen.": {},
	"rep.": {}, "pres.": {}, "hon.": {}, "e.g.": {}, "i.e.": {}, "vs.": {}, "v.": {}, "cf.": {},
	"fig.": {}, "no.": {}, "vol.": {}, "ch.": {}, "p.": {}, "pp.": {}, "approx.": {}, "est.": {},
	"dept.": {}, "jan.": {}, "feb.": {}, "mar.": {}, "apr.": {}, "jun.": {}, "jul.": {}, "aug.": {},
	"sep.": {}, "sept.": {}, "oct.": {}, "nov.": {}, "dec.": {},
}

var suffixAbbreviations = map[string]struct{}{
	"inc.": {}, "corp.": {}, "ltd.": {}, "co.": {}, "llc.": {}, "jr.": {}, "sr.": {}, "etc.": {}, "al.": {},
}

func isSentenceEnd(token, nextToken string) bool {
	trimmed := strings.TrimRight(token, `"'”’)]}`)
	if strings.HasSuffix(trimmed, "!") || strings.HasSuffix(trimmed, "?") {
		return true
	}
	if !strings.HasSuffix(trimmed, ".") {
		return false
	}
	core := strings.TrimLeft(trimmed, `"'“‘([{`)
	lower := strings.ToLower(core)
	if nextToken == "" {
		return true
	}
	nextCore := strings.TrimLeft(nextToken, `"'“‘([{`)

	if strings.HasSuffix(core, "...") {
		return !startsWithLower(nextCore)
	}
	if _, ok := prefixAbbreviations[lower]; ok {
		return false
	}
	if _, ok := suffixAbbreviations[lower]; ok {
		return !startsWithLowerOrDigit(nextCore)
	}
	if len(core) == 2 && core[0] >= 'A' && core[0] <= 'Z' && core[1] == '.' {
		return false
	}
	if isDottedAcronym(core) {
		return !startsWithLowerOrDigit(nextCore)
	}
	if len(core) >= 2 && core[len(core)-1] == '.' && core[len(core)-2] >= '0' && core[len(core)-2] <= '9' {
		return !startsWithDigit(nextCore)
	}
	return true
}

func isDottedAcronym(core string) bool {
	if strings.Count(core, ".") < 2 {
		return false
	}
	parts := strings.Split(strings.TrimSuffix(core, "."), ".")
	if len(parts) < 2 {
		return false
	}
	for _, p := range parts {
		if len(p) == 0 || len(p) > 3 {
			return false
		}
		for i := 0; i < len(p); i++ {
			c := p[i]
			if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
				return false
			}
		}
	}
	return true
}

func startsWithLower(s string) bool {
	if s == "" {
		return false
	}
	r, _ := utf8.DecodeRuneInString(s)
	return r != utf8.RuneError && unicode.IsLower(r)
}

func startsWithDigit(s string) bool {
	if s == "" {
		return false
	}
	r, _ := utf8.DecodeRuneInString(s)
	return r != utf8.RuneError && unicode.IsDigit(r)
}

func startsWithLowerOrDigit(s string) bool {
	return startsWithLower(s) || startsWithDigit(s)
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

func sumKeepDuration(keeps []KeepRange) float64 {
	var total float64
	for _, k := range keeps {
		if k.End > k.Start {
			total += k.End - k.Start
		}
	}
	return total
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
