// Package captions groups word timestamps into SRT and WebVTT text.
package captions

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	maxCueSeconds = 6.0
	maxCueChars   = 84
)

// Word is one timed transcript token.
type Word struct {
	Word  string  `json:"word"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// Cue is one caption line with start and end seconds.
type Cue struct {
	Start float64
	End   float64
	Text  string
}

// Group turns timed words into short caption cues.
func Group(words []Word) []Cue {
	var cues []Cue
	var buf []Word
	flush := func() {
		if len(buf) == 0 {
			return
		}
		cues = append(cues, Cue{
			Start: buf[0].Start,
			End:   buf[len(buf)-1].End,
			Text:  join(buf),
		})
		buf = nil
	}
	for _, w := range words {
		token := strings.TrimSpace(w.Word)
		if token == "" {
			continue
		}
		w.Word = token
		if len(buf) > 0 {
			next := join(append(append([]Word{}, buf...), w))
			dur := w.End - buf[0].Start
			if dur > maxCueSeconds || utf8.RuneCountInString(next) > maxCueChars {
				flush()
			}
		}
		buf = append(buf, w)
		if sentenceEnd(token) {
			flush()
		}
	}
	flush()
	return cues
}

// JoinChunks concatenates chunk words onto the original timeline.
// durations[i] is the length of chunk i, used as the offset for later chunks.
func JoinChunks(chunks [][]Word, durations []float64) []Word {
	var out []Word
	var offset float64
	for i, chunk := range chunks {
		out = append(out, Offset(chunk, offset)...)
		if i < len(durations) {
			offset += durations[i]
		}
	}
	return out
}

// Offset returns a copy of words shifted by offset seconds.
func Offset(words []Word, offset float64) []Word {
	out := make([]Word, len(words))
	for i, w := range words {
		w.Start += offset
		w.End += offset
		out[i] = w
	}
	return out
}

// SRT formats cues as SubRip text.
func SRT(cues []Cue) string {
	var b strings.Builder
	for i, c := range cues {
		fmt.Fprintf(&b, "%d\n%s --> %s\n%s\n", i+1, stamp(c.Start, ','), stamp(c.End, ','), c.Text)
		if i+1 < len(cues) {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// VTT formats cues as WebVTT text.
func VTT(cues []Cue) string {
	var b strings.Builder
	b.WriteString("WEBVTT\n\n")
	for i, c := range cues {
		fmt.Fprintf(&b, "%s --> %s\n%s\n", stamp(c.Start, '.'), stamp(c.End, '.'), c.Text)
		if i+1 < len(cues) {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func join(words []Word) string {
	parts := make([]string, len(words))
	for i, w := range words {
		parts[i] = w.Word
	}
	return strings.Join(parts, " ")
}

func sentenceEnd(token string) bool {
	return strings.HasSuffix(token, ".") || strings.HasSuffix(token, "!") || strings.HasSuffix(token, "?")
}

func stamp(seconds float64, sep byte) string {
	if seconds < 0 {
		seconds = 0
	}
	ms := int(seconds*1000 + 0.5)
	h := ms / 3600000
	ms %= 3600000
	m := ms / 60000
	ms %= 60000
	s := ms / 1000
	ms %= 1000
	return fmt.Sprintf("%02d:%02d:%02d%c%03d", h, m, s, sep, ms)
}
