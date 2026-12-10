// Package media wraps ffprobe/ffmpeg for duration checks and oversized splits.
package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Probe holds ffprobe basics.
type Probe struct {
	DurationS float64
	SizeBytes int64
}

// ProbeFile runs ffprobe -show_format.
func ProbeFile(ctx context.Context, path string) (*Probe, error) {
	cmd := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-show_entries", "format=duration,size",
		"-of", "json",
		path,
	)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("probe: ffprobe: %w", stderrOr(err))
	}
	var parsed struct {
		Format struct {
			Duration string `json:"duration"`
			Size     string `json:"size"`
		} `json:"format"`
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
	return &Probe{DurationS: dur, SizeBytes: size}, nil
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
	pattern := filepath.Join(dir, "part-%03d.mp3")
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-y",
		"-i", path,
		"-f", "segment",
		"-segment_time", fmt.Sprintf("%.0f", seg),
		"-reset_timestamps", "1",
		"-c", "copy",
		pattern,
	)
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
