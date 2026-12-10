package captions

import (
	"encoding/json"
	"os"
	"testing"
)

func assertCaptionsParseCleanly(t *testing.T, cues []Cue) {
	t.Helper()
	if issues := LintSRT(SRT(cues)); len(issues) > 0 {
		t.Fatalf("srt lint: %v", issues)
	}
	if issues := LintVTT(VTT(cues)); len(issues) > 0 {
		t.Fatalf("vtt lint: %v", issues)
	}
}

func TestGroupedSentenceCuesHaveValidSRTAndVTT(t *testing.T) {
	assertCaptionsParseCleanly(t, Group([]Word{
		{Word: "Hello", Start: 0.32, End: 0.6},
		{Word: "there.", Start: 0.62, End: 1.2},
		{Word: "Next", Start: 1.4, End: 1.7},
		{Word: "line.", Start: 1.72, End: 2.1},
	}))
}

func TestCuesSplitByDurationHaveValidSRTAndVTT(t *testing.T) {
	assertCaptionsParseCleanly(t, Group([]Word{
		{Word: "one", Start: 0, End: 1},
		{Word: "two", Start: 1.1, End: 2},
		{Word: "three", Start: 5.5, End: 6.4},
	}))
}

func TestSingleCueHasValidSRTAndVTT(t *testing.T) {
	assertCaptionsParseCleanly(t, []Cue{{Start: 0.32, End: 1.2, Text: "Hello there."}})
}

func TestNewsBriefWordTimestampsProduceValidCaptions(t *testing.T) {
	raw, err := os.ReadFile("testdata/news-brief-cohere.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Words []Word `json:"words"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Words) == 0 {
		t.Fatal("fixture has no words")
	}
	cues := Group(doc.Words)
	if len(cues) == 0 {
		t.Fatal("fixture produced no cues")
	}
	assertCaptionsParseCleanly(t, cues)
}

func TestSRTLintReportsOverlappingCues(t *testing.T) {
	overlapping := "1\n00:00:00,000 --> 00:00:02,000\nHello\n\n2\n00:00:01,500 --> 00:00:03,000\nThere\n"
	if issues := LintSRT(overlapping); len(issues) == 0 {
		t.Fatal("expected overlap to fail lint")
	}
}
