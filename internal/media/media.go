// Package media wraps ffprobe/ffmpeg for duration checks and oversized splits.
package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Probe holds ffprobe basics.
type Probe struct {
	DurationS  float64
	SizeBytes  int64
	FormatName string
	AudioCodec string
}

// Tags holds podcast naming metadata read from the audio container.
type Tags struct {
	Title       string
	Album       string
	Artist      string
	AlbumArtist string
	Show        string
}

// Empty reports whether no naming tags were found in the container.
func (t Tags) Empty() bool {
	return t.Title == "" && t.Album == "" && t.Artist == "" && t.AlbumArtist == "" && t.Show == ""
}

// ProbeFile runs ffprobe to inspect format metadata and the primary audio stream codec.
func ProbeFile(ctx context.Context, path string) (*Probe, error) {
	cmd := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-select_streams", "a:0",
		"-show_entries", "format=format_name,duration,size:stream=codec_name",
		"-of", "json",
		path,
	)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("probe: ffprobe: %w", stderrOr(err))
	}
	var parsed struct {
		Format struct {
			FormatName string `json:"format_name"`
			Duration   string `json:"duration"`
			Size       string `json:"size"`
		} `json:"format"`
		Streams []struct {
			CodecName string `json:"codec_name"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return nil, fmt.Errorf("probe: decode: %w", err)
	}
	dur, _ := strconv.ParseFloat(parsed.Format.Duration, 64)
	size, _ := strconv.ParseInt(parsed.Format.Size, 10, 64)
	if size == 0 {
		if st, err := os.Stat(path); err == nil {
			size = st.Size()
		}
	}
	codec := ""
	if len(parsed.Streams) > 0 {
		codec = parsed.Streams[0].CodecName
	}
	return &Probe{
		DurationS:  dur,
		SizeBytes:  size,
		FormatName: parsed.Format.FormatName,
		AudioCodec: codec,
	}, nil
}

// ReadTags returns format tags such as title, album, artist, album_artist, and show.
// Missing tags are empty.
func ReadTags(ctx context.Context, path string) (Tags, error) {
	cmd := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-show_entries", "format_tags",
		"-of", "json",
		path,
	)
	out, err := cmd.Output()
	if err != nil {
		return Tags{}, fmt.Errorf("tags: ffprobe: %w", stderrOr(err))
	}
	var parsed struct {
		Format struct {
			Tags map[string]string `json:"tags"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return Tags{}, fmt.Errorf("tags: decode: %w", err)
	}
	tags := map[string]string{}
	for k, v := range parsed.Format.Tags {
		tags[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return Tags{
		Title:       tags["title"],
		Album:       tags["album"],
		Artist:      tags["artist"],
		AlbumArtist: firstNonEmpty(tags["album_artist"], tags["album-artist"], tags["albumartist"]),
		Show:        tags["show"],
	}, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// NeedsSplit reports whether duration or size exceeds configured caps.
func NeedsSplit(p *Probe, maxDurationS float64, maxFileSizeMB int64) bool {
	if p == nil {
		return false
	}
	if maxDurationS > 0 && p.DurationS > maxDurationS {
		return true
	}
	if maxFileSizeMB > 0 && p.SizeBytes > maxFileSizeMB*1024*1024 {
		return true
	}
	return false
}

func detectSilenceWindow(ctx context.Context, path string, startS, durationS float64) ([]Span, error) {
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner",
		"-ss", fmt.Sprintf("%.3f", startS),
		"-t", fmt.Sprintf("%.3f", durationS),
		"-i", path,
		"-vn",
		"-af", "silencedetect=noise=-35dB:d=0.25",
		"-f", "null",
		"-",
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("silence window: ffmpeg: %w (%s)", err, truncate(stderr.String(), 200))
	}
	spans := ParseSilence(stderr.String())
	for i := range spans {
		spans[i].Start += startS
		spans[i].End += startS
	}
	return spans, nil
}

// ChooseSplitPoints selects split timestamps in seconds for an audio file of durationS
// so each segment is at most maxSegS, aligning cuts to nearby silence midpoints when available.
func ChooseSplitPoints(durationS, maxSegS float64, findSilence func(winStart, winDur float64) []Span) []float64 {
	if durationS <= 0 || maxSegS <= 0 || durationS <= maxSegS {
		return nil
	}
	searchWindow := min(60.0, maxSegS*0.25)
	if maxSegS >= 4 && searchWindow < 1.0 {
		searchWindow = 1.0
	}

	var points []float64
	cursor := 0.0
	for durationS-cursor > maxSegS {
		target := cursor + maxSegS
		winStart := max(cursor+maxSegS*0.5, target-searchWindow)
		winDur := target - winStart

		bestMid := 0.0
		bestDist := math.Inf(1)
		bestFound := false
		if findSilence != nil {
			for _, w := range findSilence(winStart, winDur) {
				mid := (w.Start + w.End) / 2
				if mid < winStart || mid > target || mid <= cursor {
					continue
				}
				dist := math.Abs(target - mid)
				if !bestFound || dist < bestDist {
					bestMid = mid
					bestDist = dist
					bestFound = true
				}
			}
		}

		cut := target
		if bestFound {
			cut = bestMid
		}
		cut = roundMillis(cut)
		if cut <= cursor {
			cut = roundMillis(target)
		}
		if cut <= cursor || cut >= durationS {
			break
		}
		points = append(points, cut)
		cursor = cut
	}
	return points
}

// SplitSilence writes segment files under dir using the ffmpeg segment muxer.
// Segment length is capped near maxDurationS (default 3600 if unset).
func SplitSilence(ctx context.Context, path, dir string, maxDurationS float64) ([]string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	seg := maxDurationS
	if seg <= 0 {
		seg = 3600
	}
	// Keep a small margin under the upstream decode cap.
	if seg > 60 {
		seg -= 30
	}
	probe, _ := ProbeFile(ctx, path)
	isMP3 := probe != nil && strings.EqualFold(probe.AudioCodec, "mp3")

	var splitTimes []float64
	if probe != nil && probe.DurationS > seg {
		splitTimes = ChooseSplitPoints(probe.DurationS, seg, func(ws, wd float64) []Span {
			spans, _ := detectSilenceWindow(ctx, path, ws, wd)
			return spans
		})
	}

	pattern := filepath.Join(dir, "part-%03d.mp3")
	args := []string{
		"-hide_banner", "-y",
		"-i", path,
		"-vn",
		"-f", "segment",
		"-reset_timestamps", "1",
	}
	if len(splitTimes) > 0 {
		parts := make([]string, len(splitTimes))
		for i, t := range splitTimes {
			parts[i] = fmt.Sprintf("%.3f", t)
		}
		args = append(args, "-segment_times", strings.Join(parts, ","))
	} else {
		args = append(args, "-segment_time", fmt.Sprintf("%.3f", seg))
	}
	if isMP3 {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, "-c:a", "libmp3lame", "-b:a", "128k")
	}
	args = append(args, pattern)

	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("split: ffmpeg: %w (%s)", err, truncate(stderr.String(), 200))
	}
	entries, err := filepath.Glob(filepath.Join(dir, "part-*.mp3"))
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("split: no segments produced")
	}
	sort.Strings(entries)
	return entries, nil
}

func stderrOr(err error) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		return fmt.Errorf("%w: %s", err, truncate(string(ee.Stderr), 200))
	}
	return err
}

func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
