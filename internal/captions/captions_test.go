package captions

import (
	"strings"
	"testing"
)

func TestGroupStartsNewCueAtSentenceEnd(t *testing.T) {
	words := []Word{
		{Word: "Hello", Start: 0.32, End: 0.6},
		{Word: "there.", Start: 0.62, End: 1.2},
		{Word: "Next", Start: 1.4, End: 1.7},
		{Word: "line.", Start: 1.72, End: 2.1},
	}
	cues := Group(words)
	if len(cues) != 2 {
		t.Fatalf("cues=%d %#v", len(cues), cues)
	}
	if cues[0].Text != "Hello there." || cues[0].Start != 0.32 || cues[0].End != 1.2 {
		t.Fatalf("first=%#v", cues[0])
	}
	if cues[1].Text != "Next line." {
		t.Fatalf("second=%#v", cues[1])
	}
	assertCaptionsParseCleanly(t, cues)
}

func TestGroupSplitsLongCue(t *testing.T) {
	words := []Word{
		{Word: "one", Start: 0, End: 1},
		{Word: "two", Start: 1.1, End: 2},
		{Word: "three", Start: 5.5, End: 6.4},
	}
	cues := Group(words)
	if len(cues) != 2 {
		t.Fatalf("cues=%d %#v", len(cues), cues)
	}
	if cues[0].Text != "one two" {
		t.Fatalf("first=%#v", cues[0])
	}
	if cues[1].Text != "three" {
		t.Fatalf("second=%#v", cues[1])
	}
	assertCaptionsParseCleanly(t, cues)
}

func TestSRTUsesCommaTimes(t *testing.T) {
	got := SRT([]Cue{{Start: 0.32, End: 1.2, Text: "Hello there."}})
	want := "1\n00:00:00,320 --> 00:00:01,200\nHello there.\n"
	if got != want {
		t.Fatalf("srt=%q", got)
	}
	if issues := LintSRT(got); len(issues) > 0 {
		t.Fatalf("srt lint: %v", issues)
	}
}

func TestVTTHasHeaderAndPeriodTimes(t *testing.T) {
	got := VTT([]Cue{{Start: 0.32, End: 1.2, Text: "Hello there."}})
	if !strings.HasPrefix(got, "WEBVTT\n") {
		t.Fatalf("vtt=%q", got)
	}
	if !strings.Contains(got, "00:00:00.320 --> 00:00:01.200") {
		t.Fatalf("vtt=%q", got)
	}
	if strings.Contains(got, ",") {
		t.Fatalf("vtt used comma times: %q", got)
	}
	if issues := LintVTT(got); len(issues) > 0 {
		t.Fatalf("vtt lint: %v", issues)
	}
}

func TestOffsetShiftsWordTimes(t *testing.T) {
	got := Offset([]Word{{Word: "Hi", Start: 0.5, End: 0.9}}, 10)
	if len(got) != 1 || got[0].Start != 10.5 || got[0].End != 10.9 {
		t.Fatalf("offset=%#v", got)
	}
}
