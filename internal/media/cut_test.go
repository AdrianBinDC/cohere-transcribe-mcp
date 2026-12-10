package media

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestParseSilence(t *testing.T) {
	sample := `
[silencedetect @ 0x1] silence_start: 1.25
[silencedetect @ 0x1] silence_end: 1.80 | silence_duration: 0.55
[silencedetect @ 0x1] silence_start: 10.00
[silencedetect @ 0x1] silence_end: 10.45 | silence_duration: 0.45
`
	got := ParseSilence(sample)
	if len(got) != 2 {
		t.Fatalf("len=%d got=%#v", len(got), got)
	}
	if got[0].Start != 1.25 || got[0].End != 1.80 {
		t.Fatalf("got[0]=%#v", got[0])
	}
	if got[1].Start != 10.0 || got[1].End != 10.45 {
		t.Fatalf("got[1]=%#v", got[1])
	}
}

func TestSnapSpanWithNearbySilence(t *testing.T) {
	silence := []Span{
		{Start: 4.10, End: 4.75},
		{Start: 12.20, End: 12.60},
	}
	got := SnapSpan(5.00, 12.00, silence, 30.0)
	if got.Start != 4.75 || got.End != 12.20 {
		t.Fatalf("got=%#v, want [4.75, 12.20]", got)
	}
}

func TestSnapSpanFallbackWhenNoSilenceNearEdge(t *testing.T) {
	// Silence exists far away, not near [10.0, 20.0].
	silence := []Span{
		{Start: 0.0, End: 1.0},
		{Start: 25.0, End: 26.0},
	}
	got := SnapSpan(10.0, 20.0, silence, 30.0)
	if got.Start != 10.0 || got.End != 20.0 {
		t.Fatalf("got=%#v, want exact word-time edges [10.0, 20.0]", got)
	}

	// Empty silence slice also keeps word-time edges.
	gotEmpty := SnapSpan(10.1234, 20.5678, nil, 30.0)
	if gotEmpty.Start != 10.123 || gotEmpty.End != 20.568 {
		t.Fatalf("gotEmpty=%#v", gotEmpty)
	}
}

func TestMergeSpans(t *testing.T) {
	in := []Span{
		{Start: 10.0, End: 15.0},
		{Start: 1.0, End: 5.0},
		{Start: 5.2, End: 8.0},
		{Start: 20.0, End: 20.0}, // zero length dropped
	}
	got := MergeSpans(in, DefaultMergeGapS)
	if len(got) != 2 {
		t.Fatalf("len=%d got=%#v", len(got), got)
	}
	if got[0] != (Span{Start: 1.0, End: 8.0}) || got[1] != (Span{Start: 10.0, End: 15.0}) {
		t.Fatalf("got=%#v", got)
	}
}

func TestCutMP3(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.wav")
	cmd := exec.Command("ffmpeg", "-hide_banner", "-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=4", src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate wav: %v (%s)", err, string(out))
	}
	dest := filepath.Join(dir, "clip.mp3")
	if err := CutMP3(context.Background(), src, Span{Start: 0.5, End: 1.7}, dest); err != nil {
		t.Fatalf("CutMP3: %v", err)
	}
	st, err := os.Stat(dest)
	if err != nil || st.Size() == 0 {
		t.Fatalf("dest missing or empty: err=%v", err)
	}
	if _, err := exec.LookPath("ffprobe"); err == nil {
		p, err := ProbeFile(context.Background(), dest)
		if err != nil {
			t.Fatalf("ProbeFile: %v", err)
		}
		if math.Abs(p.DurationS-1.2) > 0.35 {
			t.Fatalf("duration=%.3f want ~1.2", p.DurationS)
		}
	}
}

func TestCutAndJoinMP3(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.wav")
	// Generate a 4-second synthetic tone so tests need no audio fixtures.
	cmd := exec.Command("ffmpeg", "-hide_banner", "-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=4", src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate wav: %v (%s)", err, string(out))
	}
	dest := filepath.Join(dir, "out.mp3")
	keeps := []Span{
		{Start: 0.2, End: 1.2},
		{Start: 2.5, End: 3.5},
	}
	if err := CutAndJoinMP3(context.Background(), src, keeps, dest); err != nil {
		t.Fatalf("CutAndJoinMP3: %v", err)
	}
	st, err := os.Stat(dest)
	if err != nil || st.Size() == 0 {
		t.Fatalf("dest missing or empty: err=%v", err)
	}
	if _, err := exec.LookPath("ffprobe"); err == nil {
		p, err := ProbeFile(context.Background(), dest)
		if err != nil {
			t.Fatalf("ProbeFile: %v", err)
		}
		// Two 1.0s clips -> ~2.0s MP3 (allow minor MP3 frame padding).
		if math.Abs(p.DurationS-2.0) > 0.3 {
			t.Fatalf("duration=%.3f want ~2.0", p.DurationS)
		}
	}
}
