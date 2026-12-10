package captions

import "testing"

func TestJoinChunksOffsetsLaterWords(t *testing.T) {
	got := JoinChunks(
		[][]Word{
			{{Word: "One.", Start: 0.1, End: 0.4}},
			{{Word: "Two.", Start: 0.2, End: 0.5}},
		},
		[]float64{10, 8},
	)
	if len(got) != 2 {
		t.Fatalf("words=%#v", got)
	}
	if got[0].Start != 0.1 {
		t.Fatalf("first=%#v", got[0])
	}
	if got[1].Start != 10.2 || got[1].End != 10.5 {
		t.Fatalf("second=%#v", got[1])
	}
}
