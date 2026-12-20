package media

import (
	"bytes"
	"context"
	"log/slog"
	"math"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNeedsSplit(t *testing.T) {
	p := &Probe{DurationS: 4000, SizeBytes: 100}
	if !NeedsSplit(p, 3900, 700) {
		t.Fatal("expected duration split")
	}
	p2 := &Probe{DurationS: 10, SizeBytes: 800 * 1024 * 1024}
	if !NeedsSplit(p2, 3900, 700) {
		t.Fatal("expected size split")
	}
	p3 := &Probe{DurationS: 10, SizeBytes: 100}
	if NeedsSplit(p3, 3900, 700) {
		t.Fatal("expected no split")
	}
}

func TestChooseSplitPoints(t *testing.T) {
	if got := ChooseSplitPoints(50, 60, nil); got != nil {
		t.Fatalf("expected nil when duration <= maxSegS, got %v", got)
	}
	if got := ChooseSplitPoints(0, 60, nil); got != nil {
		t.Fatalf("expected nil for zero duration, got %v", got)
	}
	if got := ChooseSplitPoints(100, 0, nil); got != nil {
		t.Fatalf("expected nil for zero maxSegS, got %v", got)
	}

	// Silence midpoint closest to target inside [winStart, target] is chosen.
	got := ChooseSplitPoints(100, 60, func(winStart, winDur float64) []Span {
		if winStart != 45 || winDur != 15 {
			t.Fatalf("unexpected window: start=%v dur=%v", winStart, winDur)
		}
		return []Span{
			{Start: 51.0, End: 53.0}, // mid 52.0
			{Start: 56.5, End: 57.5}, // mid 57.0 (closest to 60)
			{Start: 40.0, End: 42.0}, // outside [45, 60]
		}
	})
	want := []float64{57.0}
	if !slices.Equal(got, want) {
		t.Fatalf("got=%v want=%v", got, want)
	}

	// Fallback to fixed target when no silence exists.
	gotFallback := ChooseSplitPoints(130, 60, func(_, _ float64) []Span {
		return nil
	})
	wantFallback := []float64{60.0, 120.0}
	if !slices.Equal(gotFallback, wantFallback) {
		t.Fatalf("fallback got=%v want=%v", gotFallback, wantFallback)
	}

	// Multiple split points aligned to silence.
	gotMulti := ChooseSplitPoints(150, 60, func(winStart, _ float64) []Span {
		if winStart < 50 {
			return []Span{{Start: 56.0, End: 58.0}} // mid 57
		}
		return []Span{{Start: 111.0, End: 113.0}} // mid 112
	})
	wantMulti := []float64{57.0, 112.0}
	if !slices.Equal(gotMulti, wantMulti) {
		t.Fatalf("multi got=%v want=%v", gotMulti, wantMulti)
	}
}

func TestSplitSilenceFormats(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}

	encodersOut, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg -encoders: %v", err)
	}
	encoders := string(encodersOut)

	cases := []struct {
		name       string
		ext        string
		codecArgs  []string
		reqEncoder string
	}{
		{name: "mp3", ext: ".mp3", codecArgs: []string{"-c:a", "libmp3lame", "-b:a", "128k"}, reqEncoder: "libmp3lame"},
		{name: "m4a", ext: ".m4a", codecArgs: []string{"-c:a", "aac", "-b:a", "128k"}, reqEncoder: "aac"},
		{name: "wav", ext: ".wav", codecArgs: []string{"-c:a", "pcm_s16le"}},
	}
	switch {
	case strings.Contains(encoders, "libvorbis"):
		cases = append(cases, struct {
			name       string
			ext        string
			codecArgs  []string
			reqEncoder string
		}{name: "ogg", ext: ".ogg", codecArgs: []string{"-c:a", "libvorbis"}, reqEncoder: "libvorbis"})
	case strings.Contains(encoders, "libopus"):
		cases = append(cases, struct {
			name       string
			ext        string
			codecArgs  []string
			reqEncoder string
		}{name: "ogg", ext: ".ogg", codecArgs: []string{"-c:a", "libopus"}, reqEncoder: "libopus"})
	default:
		cases = append(cases, struct {
			name       string
			ext        string
			codecArgs  []string
			reqEncoder string
		}{name: "ogg", ext: ".ogg", reqEncoder: "libvorbis/libopus"})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.reqEncoder != "" && !strings.Contains(encoders, tc.reqEncoder) {
				t.Skipf("encoder %s not available", tc.reqEncoder)
			}
			ctx := context.Background()
			tmp := t.TempDir()
			src := filepath.Join(tmp, "input"+tc.ext)

			// 3.6s tone + 0.8s silence (midpoint ~4.0s) + 4.6s tone = 9.0s total.
			args := []string{
				"-hide_banner", "-y",
				"-f", "lavfi", "-i", "sine=frequency=440:duration=3.6",
				"-f", "lavfi", "-i", "anullsrc=r=44100:cl=mono:d=0.8",
				"-f", "lavfi", "-i", "sine=frequency=440:duration=4.6",
				"-filter_complex", "[0:a][1:a][2:a]concat=n=3:v=0:a=1[a]",
				"-map", "[a]",
			}
			args = append(args, tc.codecArgs...)
			args = append(args, src)
			if out, err := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput(); err != nil {
				t.Fatalf("generate %s: %v (%s)", tc.name, err, string(out))
			}

			srcProbe, err := ProbeFile(ctx, nil, src)
			if err != nil {
				t.Fatalf("ProbeFile(src): %v", err)
			}

			outDir := filepath.Join(tmp, "parts")
			parts, err := SplitSilence(ctx, nil, src, outDir, 5.0)
			if err != nil {
				t.Fatalf("SplitSilence: %v", err)
			}
			if len(parts) < 2 {
				t.Fatalf("len(parts)=%d, want >= 2", len(parts))
			}

			var totalDur float64
			var firstDur float64
			for i, p := range parts {
				pp, err := ProbeFile(ctx, nil, p)
				if err != nil {
					t.Fatalf("ProbeFile(part %d): %v", i, err)
				}
				if pp.AudioCodec != "mp3" {
					t.Fatalf("part %d codec=%q, want mp3", i, pp.AudioCodec)
				}
				if pp.SizeBytes <= 0 || pp.DurationS <= 0 {
					t.Fatalf("part %d invalid probe: %+v", i, pp)
				}
				if i == 0 {
					firstDur = pp.DurationS
				}
				totalDur += pp.DurationS
			}

			if math.Abs(totalDur-srcProbe.DurationS) > 0.5 {
				t.Fatalf("totalDur=%.3f srcDur=%.3f diff too large", totalDur, srcProbe.DurationS)
			}
			if firstDur < 3.5 || firstDur > 4.5 {
				t.Fatalf("firstDur=%.3f, expected cut near 4.0s silence gap rather than 5.0s", firstDur)
			}
		})
	}
}

func TestProbeFileLogsWithoutPath(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not available")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "SECRET-MARKER-src.wav")
	args := []string{"-hide_banner", "-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-ar", "24000", "-ac", "1", src}
	if out, err := exec.CommandContext(context.Background(), "ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg fixture: %v: %s", err, out)
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if _, err := ProbeFile(context.Background(), log, src); err != nil {
		t.Fatalf("ProbeFile: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, `"msg":"media op"`) || !strings.Contains(out, `"cmd":"ffprobe"`) || !strings.Contains(out, `"duration_ms"`) {
		t.Fatalf("expected media op debug record, got %s", out)
	}
	if strings.Contains(out, dir) || strings.Contains(out, "SECRET-MARKER") {
		t.Fatalf("log leaked path: %s", out)
	}
}

func TestProbeWithTagsReturnsProbeAndTags(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not available")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "episode-42.mp3")
	args := []string{
		"-hide_banner", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-ar", "24000", "-ac", "1",
		"-metadata", "title=Episode 42",
		"-metadata", "album=Example Podcast",
		"-c:a", "libmp3lame", "-b:a", "48k",
		src,
	}
	if out, err := exec.CommandContext(context.Background(), "ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg fixture: %v: %s", err, out)
	}
	p, tags, err := ProbeWithTags(context.Background(), nil, src)
	if err != nil {
		t.Fatalf("ProbeWithTags: %v", err)
	}
	if p == nil || math.Abs(p.DurationS-1.0) > 0.25 || p.AudioCodec != "mp3" {
		t.Fatalf("unexpected probe: %+v", p)
	}
	if tags.Title != "Episode 42" || tags.Album != "Example Podcast" {
		t.Fatalf("unexpected tags: %+v", tags)
	}
}
