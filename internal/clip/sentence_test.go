package clip

import (
	"testing"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/digest"
)

func TestAnchorQuoteKeepsAbbreviationSentenceIntact(t *testing.T) {
	words := []captions.Word{
		{Word: "Welcome.", Start: 0.0, End: 0.5},
		{Word: "Dr.", Start: 1.0, End: 1.2},
		{Word: "Smith", Start: 1.2, End: 1.6},
		{Word: "visited", Start: 1.6, End: 2.0},
		{Word: "the", Start: 2.0, End: 2.1},
		{Word: "U.S.", Start: 2.1, End: 2.5},
		{Word: "capital.", Start: 2.5, End: 3.0},
		{Word: "Goodbye.", Start: 3.5, End: 4.0},
	}

	sents := digest.BuildSentences(words)
	if len(sents) != 3 {
		t.Fatalf("expected 3 sentences, got %d: %#v", len(sents), sents)
	}
	if sents[1].Text != "Dr. Smith visited the U.S. capital." {
		t.Fatalf("unexpected middle sentence: %q", sents[1].Text)
	}

	first, last, ok := AnchorQuote("Dr. Smith visited the U.S. capital.", sents)
	if !ok || first != 1 || last != 1 {
		t.Fatalf("AnchorQuote got first=%d last=%d ok=%v sents=%#v", first, last, ok, sents)
	}
}
