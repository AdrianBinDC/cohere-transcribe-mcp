package media

import (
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
