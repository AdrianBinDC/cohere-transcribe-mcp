package media

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

const (
	// DefaultMergeGapS merges adjacent keep spans separated by less than this gap.
	DefaultMergeGapS = 0.35

	silenceSnapBeforeS = 0.70
	silenceSnapAfterS  = 0.70
	silenceSnapOverlap = 0.05
)

var (
	reSilenceStart = regexp.MustCompile(`silence_start:\s*([0-9]+(?:\.[0-9]+)?)`)
	reSilenceEnd   = regexp.MustCompile(`silence_end:\s*([0-9]+(?:\.[0-9]+)?)`)
)

// Span is a [Start, End] interval in seconds on an audio timeline.
type Span struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// DetectSilenceRange runs ffmpeg silencedetect on [start, end] and returns
// detected quiet windows shifted back onto the original timeline.
func DetectSilenceRange(ctx context.Context, log *slog.Logger, path string, start, end float64) ([]Span, error) {
	t0 := time.Now()
	if start < 0 {
		start = 0
	}
	if end <= start {
		debugMediaOp(log, "ffmpeg", t0, "span_count", 0)
		return nil, nil
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", detectSilenceRangeArgs(path, start, end-start)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		warnMediaOp(log, "ffmpeg", t0, err)
		return nil, fmt.Errorf("silence: ffmpeg: %w", err)
	}
	spans := ParseSilence(stderr.String())
	for i := range spans {
		spans[i].Start = roundMillis(spans[i].Start + start)
		spans[i].End = roundMillis(spans[i].End + start)
	}
	debugMediaOp(log, "ffmpeg", t0, "span_count", len(spans))
	return spans, nil
}

func detectSilenceRangeArgs(path string, start, dur float64) []string {
	return []string{
		"-hide_banner",
		"-ss", fmt.Sprintf("%.3f", start),
		"-i", path,
		"-t", fmt.Sprintf("%.3f", dur),
		"-af", "silencedetect=noise=-35dB:d=0.25",
		"-f", "null",
		"-",
	}
}

// DetectSilence runs ffmpeg silencedetect and returns detected quiet windows.
func DetectSilence(ctx context.Context, log *slog.Logger, path string) ([]Span, error) {
	t0 := time.Now()
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner",
		"-i", path,
		"-af", "silencedetect=noise=-35dB:d=0.25",
		"-f", "null",
		"-",
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		warnMediaOp(log, "ffmpeg", t0, err)
		return nil, fmt.Errorf("silence: ffmpeg: %w", err)
	}
	spans := ParseSilence(stderr.String())
	debugMediaOp(log, "ffmpeg", t0, "span_count", len(spans))
	return spans, nil
}

// ParseSilence extracts silence_start/silence_end pairs from ffmpeg stderr.
func ParseSilence(stderr string) []Span {
	var windows []Span
	var start float64
	haveStart := false
	for _, line := range strings.Split(stderr, "\n") {
		if m := reSilenceStart.FindStringSubmatch(line); len(m) == 2 {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil {
				start = v
				haveStart = true
			}
		}
		if m := reSilenceEnd.FindStringSubmatch(line); len(m) == 2 && haveStart {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil && v >= start {
				windows = append(windows, Span{Start: start, End: v})
			}
			haveStart = false
		}
	}
	return windows
}

// SnapSpan snaps [start, end] edges to nearby silence windows when available.
// If no silence is near an edge, that edge stays on the word-time boundary.
func SnapSpan(start, end float64, silence []Span, duration float64) Span {
	if start < 0 {
		start = 0
	}
	if duration > 0 && end > duration {
		end = duration
	}
	sa := start
	sb := end

	for _, w := range silence {
		if w.End >= start-silenceSnapBeforeS && w.End <= start+silenceSnapOverlap {
			sa = w.End
		}
	}
	for _, w := range silence {
		if w.Start >= end-silenceSnapOverlap && w.Start <= end+silenceSnapAfterS {
			sb = w.Start
			break
		}
	}

	if sa < 0 {
		sa = 0
	}
	if duration > 0 && sb > duration {
		sb = duration
	}
	if sb <= sa {
		sa, sb = start, end
	}
	return Span{Start: roundMillis(sa), End: roundMillis(sb)}
}

// MergeSpans sorts spans and merges overlapping or nearby spans within gapS.
func MergeSpans(spans []Span, gapS float64) []Span {
	valid := make([]Span, 0, len(spans))
	for _, s := range spans {
		if s.End > s.Start {
			valid = append(valid, s)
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
	merged := []Span{valid[0]}
	for _, s := range valid[1:] {
		last := &merged[len(merged)-1]
		if s.Start <= last.End+gapS {
			if s.End > last.End {
				last.End = s.End
			}
		} else {
			merged = append(merged, s)
		}
	}
	return merged
}

// Speech MP3 encoding defaults and bounds.
const (
	DefaultAudioBitrateKbps = 48
	MinAudioBitrateKbps     = 16
	MaxAudioBitrateKbps     = 320
)

func normalizeBitrateKbps(kbps int) int {
	if kbps <= 0 {
		return DefaultAudioBitrateKbps
	}
	return kbps
}

func sampleRateForBitrate(kbps int) string {
	if normalizeBitrateKbps(kbps) <= 64 {
		return "24000"
	}
	return "44100"
}

// CutAndJoinMP3 extracts keeps from srcPath and joins them into one speech MP3 at destPath.
func CutAndJoinMP3(ctx context.Context, log *slog.Logger, srcPath string, keeps []Span, destPath string) error {
	return CutAndJoinMP3WithBitrate(ctx, log, srcPath, keeps, destPath, DefaultAudioBitrateKbps)
}

// CutAndJoinMP3WithBitrate extracts keeps from srcPath and joins them into one speech MP3 at destPath.
func CutAndJoinMP3WithBitrate(ctx context.Context, log *slog.Logger, srcPath string, keeps []Span, destPath string, bitrateKbps int) error {
	t0 := time.Now()
	kbps := normalizeBitrateKbps(bitrateKbps)
	sampleRate := sampleRateForBitrate(kbps)
	if len(keeps) == 0 {
		warnMediaOp(log, "ffmpeg", t0, fmt.Errorf("cut: no keep spans"))
		return fmt.Errorf("cut: no keep spans")
	}
	destDir := filepath.Dir(destPath)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		warnMediaOp(log, "ffmpeg", t0, err)
		return fmt.Errorf("cut: mkdir: %w", err)
	}
	work, err := os.MkdirTemp("", "ctm-cut-*")
	if err != nil {
		warnMediaOp(log, "ffmpeg", t0, err)
		return fmt.Errorf("cut: tempdir: %w", err)
	}
	defer func() { _ = os.RemoveAll(work) }()

	var validKeeps []Span
	for _, sp := range keeps {
		if sp.End > sp.Start {
			validKeeps = append(validKeeps, sp)
		}
	}
	if len(validKeeps) == 0 {
		warnMediaOp(log, "ffmpeg", t0, fmt.Errorf("cut: no valid keep spans"))
		return fmt.Errorf("cut: no valid keep spans")
	}

	parts := make([]string, len(validKeeps))
	workers := min(runtime.NumCPU(), 4)
	if workers < 1 {
		workers = 1
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(workers)
	for i, sp := range validKeeps {
		i, sp := i, sp
		part := filepath.Join(work, fmt.Sprintf("keep-%03d.wav", i))
		parts[i] = part
		g.Go(func() error {
			cmd := exec.CommandContext(gctx, "ffmpeg", cutSegmentArgs(srcPath, sp, sampleRate, part)...)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("cut: segment %d: %w", i, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		warnMediaOp(log, "ffmpeg", t0, err)
		return err
	}

	var concat strings.Builder
	for _, part := range parts {
		fmt.Fprintf(&concat, "file '%s'\n", escapeConcatPath(part))
	}
	listing := filepath.Join(work, "concat.txt")
	if err := os.WriteFile(listing, []byte(concat.String()), 0o600); err != nil {
		warnMediaOp(log, "ffmpeg", t0, err)
		return fmt.Errorf("cut: concat list: %w", err)
	}

	tmpFile, err := os.CreateTemp(destDir, ".digest-*.tmp.mp3")
	if err != nil {
		warnMediaOp(log, "ffmpeg", t0, err)
		return fmt.Errorf("cut: temp output: %w", err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-y",
		"-f", "concat",
		"-safe", "0",
		"-i", listing,
		"-c:a", "libmp3lame",
		"-b:a", fmt.Sprintf("%dk", kbps),
		tmpPath,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		warnMediaOp(log, "ffmpeg", t0, err)
		return fmt.Errorf("cut: join mp3: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		warnMediaOp(log, "ffmpeg", t0, err)
		return fmt.Errorf("cut: rename: %w", err)
	}
	cleanupTmp = false
	debugMediaOp(log, "ffmpeg", t0, "keep_count", len(keeps))
	return nil
}

// CutMP3 extracts one span from srcPath into a mono speech MP3 at destPath.
func CutMP3(ctx context.Context, log *slog.Logger, srcPath string, span Span, destPath string) error {
	return CutMP3WithBitrate(ctx, log, srcPath, span, destPath, DefaultAudioBitrateKbps)
}

// CutMP3WithBitrate extracts one span from srcPath into a mono speech MP3 at destPath.
func CutMP3WithBitrate(ctx context.Context, log *slog.Logger, srcPath string, span Span, destPath string, bitrateKbps int) error {
	t0 := time.Now()
	if span.End <= span.Start {
		warnMediaOp(log, "ffmpeg", t0, fmt.Errorf("cut: invalid span"))
		return fmt.Errorf("cut: invalid span")
	}
	destDir := filepath.Dir(destPath)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		warnMediaOp(log, "ffmpeg", t0, err)
		return fmt.Errorf("cut: mkdir: %w", err)
	}
	tmpFile, err := os.CreateTemp(destDir, ".clip-*.tmp.mp3")
	if err != nil {
		warnMediaOp(log, "ffmpeg", t0, err)
		return fmt.Errorf("cut: temp output: %w", err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	cmd := exec.CommandContext(ctx, "ffmpeg", cutMP3Args(srcPath, span, bitrateKbps, tmpPath)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		warnMediaOp(log, "ffmpeg", t0, err)
		return fmt.Errorf("cut: clip mp3: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		warnMediaOp(log, "ffmpeg", t0, err)
		return fmt.Errorf("cut: rename: %w", err)
	}
	cleanupTmp = false
	debugMediaOp(log, "ffmpeg", t0, "audio_duration_s", span.End-span.Start)
	return nil
}

func cutSegmentArgs(srcPath string, span Span, sampleRate, outPath string) []string {
	return []string{
		"-hide_banner", "-y",
		"-ss", fmt.Sprintf("%.3f", span.Start),
		"-i", srcPath,
		"-t", fmt.Sprintf("%.3f", span.End-span.Start),
		"-vn",
		"-ac", "1",
		"-ar", sampleRate,
		outPath,
	}
}

func cutMP3Args(srcPath string, span Span, bitrateKbps int, outPath string) []string {
	kbps := normalizeBitrateKbps(bitrateKbps)
	return []string{
		"-hide_banner", "-y",
		"-ss", fmt.Sprintf("%.3f", span.Start),
		"-i", srcPath,
		"-t", fmt.Sprintf("%.3f", span.End-span.Start),
		"-vn",
		"-ac", "1",
		"-ar", sampleRateForBitrate(kbps),
		"-c:a", "libmp3lame",
		"-b:a", fmt.Sprintf("%dk", kbps),
		outPath,
	}
}

func escapeConcatPath(p string) string {
	return strings.ReplaceAll(p, "'", "'\\''")
}

func roundMillis(v float64) float64 {
	return math.Round(v*1000) / 1000
}
