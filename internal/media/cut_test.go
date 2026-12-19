package media

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	if err := CutMP3(context.Background(), nil, src, Span{Start: 0.5, End: 1.7}, dest); err != nil {
		t.Fatalf("CutMP3: %v", err)
	}
	st, err := os.Stat(dest)
	if err != nil || st.Size() == 0 {
		t.Fatalf("dest missing or empty: err=%v", err)
	}
	if _, err := exec.LookPath("ffprobe"); err == nil {
		p, err := ProbeFile(context.Background(), nil, dest)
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
	if err := CutAndJoinMP3(context.Background(), nil, src, keeps, dest); err != nil {
		t.Fatalf("CutAndJoinMP3: %v", err)
	}
	st, err := os.Stat(dest)
	if err != nil || st.Size() == 0 {
		t.Fatalf("dest missing or empty: err=%v", err)
	}
	if _, err := exec.LookPath("ffprobe"); err == nil {
		p, err := ProbeFile(context.Background(), nil, dest)
		if err != nil {
			t.Fatalf("ProbeFile: %v", err)
		}
		// Two 1.0s clips -> ~2.0s MP3 (allow minor MP3 frame padding).
		if math.Abs(p.DurationS-2.0) > 0.3 {
			t.Fatalf("duration=%.3f want ~2.0", p.DurationS)
		}
	}
}

func TestFastSeekArgOrdering(t *testing.T) {
	assertFastSeek := func(t *testing.T, args []string, wantStart, wantDur, wantIn string) {
		t.Helper()
		ssIdx := slices.Index(args, "-ss")
		iIdx := slices.Index(args, "-i")
		tIdx := slices.Index(args, "-t")
		if ssIdx < 0 || iIdx < 0 || tIdx < 0 {
			t.Fatalf("missing required flags in %v", args)
		}
		if ssIdx >= iIdx {
			t.Fatalf("-ss (%d) must precede -i (%d) in %v", ssIdx, iIdx, args)
		}
		if tIdx <= iIdx {
			t.Fatalf("-t (%d) must follow -i (%d) in %v", tIdx, iIdx, args)
		}
		if args[ssIdx+1] != wantStart {
			t.Fatalf("-ss value=%q want %q", args[ssIdx+1], wantStart)
		}
		if args[iIdx+1] != wantIn {
			t.Fatalf("-i value=%q want %q", args[iIdx+1], wantIn)
		}
		if args[tIdx+1] != wantDur {
			t.Fatalf("-t value=%q want %q", args[tIdx+1], wantDur)
		}
	}

	mp3 := cutMP3Args("in.wav", Span{Start: 12.345, End: 20.845}, 0, "out.mp3")
	assertFastSeek(t, mp3, "12.345", "8.500", "in.wav")
	for _, flag := range []string{"-vn", "-ac", "1", "-ar", "24000", "-c:a", "libmp3lame", "-b:a", "48k", "out.mp3"} {
		if !slices.Contains(mp3, flag) {
			t.Fatalf("cutMP3Args missing %q: %v", flag, mp3)
		}
	}

	mp3High := cutMP3Args("in.wav", Span{Start: 12.345, End: 20.845}, 96, "out.mp3")
	for _, flag := range []string{"-vn", "-ac", "1", "-ar", "44100", "-c:a", "libmp3lame", "-b:a", "96k", "out.mp3"} {
		if !slices.Contains(mp3High, flag) {
			t.Fatalf("cutMP3Args(96) missing %q: %v", flag, mp3High)
		}
	}

	seg := cutSegmentArgs("in.wav", Span{Start: 5.0, End: 7.25}, "24000", "seg.wav")
	assertFastSeek(t, seg, "5.000", "2.250", "in.wav")
	for _, flag := range []string{"-vn", "-ac", "1", "-ar", "24000", "seg.wav"} {
		if !slices.Contains(seg, flag) {
			t.Fatalf("cutSegmentArgs missing %q: %v", flag, seg)
		}
	}

	sil := detectSilenceRangeArgs("in.wav", 97.0, 21.0)
	assertFastSeek(t, sil, "97.000", "21.000", "in.wav")
	if !slices.Contains(sil, "silencedetect=noise=-35dB:d=0.25") {
		t.Fatalf("detectSilenceRangeArgs missing silencedetect filter: %v", sil)
	}
}

func TestDetectSilenceRange(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "gapped.wav")
	// 10s WAV: tone [0,2], silence [2,3], tone [3,6], silence [6,7], tone [7,10].
	cmd := exec.Command("ffmpeg", "-hide_banner", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=2",
		"-f", "lavfi", "-i", "anullsrc=channel_layout=mono:sample_rate=44100:duration=1",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=3",
		"-f", "lavfi", "-i", "anullsrc=channel_layout=mono:sample_rate=44100:duration=1",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=3",
		"-filter_complex", "[0:a][1:a][2:a][3:a][4:a]concat=n=5:v=0:a=1[out]",
		"-map", "[out]",
		src,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate wav: %v (%s)", err, string(out))
	}

	if got, err := DetectSilenceRange(context.Background(), nil, src, 5.0, 5.0); err != nil || got != nil {
		t.Fatalf("empty range got=%#v err=%v", got, err)
	}

	// Window [4.5, 9.0] should see [6.0, 7.0] shifted onto original timeline, and exclude [2.0, 3.0].
	got, err := DetectSilenceRange(context.Background(), nil, src, 4.5, 9.0)
	if err != nil {
		t.Fatalf("DetectSilenceRange: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("len=%d got=%#v want 1 silence window near [6.0, 7.0]", len(got), got)
	}
	if math.Abs(got[0].Start-6.0) > 0.15 || math.Abs(got[0].End-7.0) > 0.15 {
		t.Fatalf("got=%#v want ~[6.0, 7.0]", got[0])
	}
}

func TestCutLateSpans(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "long.wav")
	cmd := exec.Command("ffmpeg", "-hide_banner", "-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=10", src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate wav: %v (%s)", err, string(out))
	}

	clipDest := filepath.Join(dir, "late-clip.mp3")
	if err := CutMP3(context.Background(), nil, src, Span{Start: 6.5, End: 8.5}, clipDest); err != nil {
		t.Fatalf("CutMP3 late span: %v", err)
	}
	joinDest := filepath.Join(dir, "late-join.mp3")
	if err := CutAndJoinMP3(context.Background(), nil, src, []Span{
		{Start: 4.0, End: 5.5},
		{Start: 7.5, End: 9.0},
	}, joinDest); err != nil {
		t.Fatalf("CutAndJoinMP3 late spans: %v", err)
	}

	if _, err := exec.LookPath("ffprobe"); err == nil {
		cp, err := ProbeFile(context.Background(), nil, clipDest)
		if err != nil {
			t.Fatalf("ProbeFile clip: %v", err)
		}
		if math.Abs(cp.DurationS-2.0) > 0.3 {
			t.Fatalf("clip duration=%.3f want ~2.0", cp.DurationS)
		}
		jp, err := ProbeFile(context.Background(), nil, joinDest)
		if err != nil {
			t.Fatalf("ProbeFile join: %v", err)
		}
		if math.Abs(jp.DurationS-3.0) > 0.35 {
			t.Fatalf("join duration=%.3f want ~3.0", jp.DurationS)
		}
	}
}
