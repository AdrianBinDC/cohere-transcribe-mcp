package captions

import (
	"fmt"
	"strconv"
	"strings"
)

// LintIssue is one caption problem found by the Go checker.
type LintIssue struct {
	Cue  int
	Rule string
}

func (i LintIssue) String() string {
	return fmt.Sprintf("cue %d: %s", i.Cue, i.Rule)
}

type parsedCue struct {
	start float64
	end   float64
	text  string
}

// LintSRT checks SubRip structure, timing, and overlaps.
func LintSRT(src string) []LintIssue {
	cues, issues := parseSRT(src)
	return append(issues, lintCues(cues)...)
}

// LintVTT checks WebVTT structure, timing, and overlaps.
func LintVTT(src string) []LintIssue {
	cues, issues := parseVTT(src)
	return append(issues, lintCues(cues)...)
}

func lintCues(cues []parsedCue) []LintIssue {
	var issues []LintIssue
	prevEnd := -1.0
	for i, c := range cues {
		n := i + 1
		if strings.TrimSpace(c.text) == "" {
			issues = append(issues, LintIssue{Cue: n, Rule: "empty cue"})
		}
		if c.end <= c.start {
			issues = append(issues, LintIssue{Cue: n, Rule: "end is not after start"})
		}
		if i > 0 && c.start < prevEnd {
			issues = append(issues, LintIssue{Cue: n, Rule: "overlaps previous cue"})
		}
		if c.end > prevEnd {
			prevEnd = c.end
		}
	}
	if len(cues) == 0 {
		issues = append(issues, LintIssue{Cue: 0, Rule: "no cues"})
	}
	return issues
}

func parseSRT(src string) ([]parsedCue, []LintIssue) {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	blocks := strings.Split(strings.TrimSpace(src), "\n\n")
	var cues []parsedCue
	var issues []LintIssue
	if strings.TrimSpace(src) == "" {
		return nil, []LintIssue{{Cue: 0, Rule: "empty srt"}}
	}
	for i, block := range blocks {
		lines := strings.Split(strings.TrimSpace(block), "\n")
		if len(lines) < 3 {
			issues = append(issues, LintIssue{Cue: i + 1, Rule: "srt cue is incomplete"})
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(lines[0]))
		if err != nil || n != i+1 {
			issues = append(issues, LintIssue{Cue: i + 1, Rule: "srt index is not sequential"})
		}
		start, end, ok := parseRange(lines[1], ',')
		if !ok {
			issues = append(issues, LintIssue{Cue: i + 1, Rule: "srt timestamp is invalid"})
			continue
		}
		cues = append(cues, parsedCue{start: start, end: end, text: strings.Join(lines[2:], "\n")})
	}
	return cues, issues
}

func parseVTT(src string) ([]parsedCue, []LintIssue) {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	src = strings.TrimSpace(src)
	var issues []LintIssue
	if !strings.HasPrefix(src, "WEBVTT") {
		return nil, []LintIssue{{Cue: 0, Rule: "missing WEBVTT header"}}
	}
	body := strings.TrimSpace(strings.TrimPrefix(src, "WEBVTT"))
	if body == "" {
		return nil, issues
	}
	blocks := strings.Split(body, "\n\n")
	var cues []parsedCue
	for i, block := range blocks {
		lines := strings.Split(strings.TrimSpace(block), "\n")
		timeLine := 0
		if len(lines) > 0 && !strings.Contains(lines[0], "-->") {
			timeLine = 1
		}
		if timeLine >= len(lines) || !strings.Contains(lines[timeLine], "-->") {
			issues = append(issues, LintIssue{Cue: i + 1, Rule: "vtt cue is incomplete"})
			continue
		}
		start, end, ok := parseRange(lines[timeLine], '.')
		if !ok {
			issues = append(issues, LintIssue{Cue: i + 1, Rule: "vtt timestamp is invalid"})
			continue
		}
		text := ""
		if timeLine+1 < len(lines) {
			text = strings.Join(lines[timeLine+1:], "\n")
		}
		cues = append(cues, parsedCue{start: start, end: end, text: text})
	}
	return cues, issues
}

func parseRange(line string, sep byte) (float64, float64, bool) {
	parts := strings.Split(line, "-->")
	if len(parts) != 2 {
		return 0, 0, false
	}
	start, ok1 := parseStamp(strings.TrimSpace(parts[0]), sep)
	endField := strings.Fields(strings.TrimSpace(parts[1]))
	if len(endField) == 0 {
		return 0, 0, false
	}
	end, ok2 := parseStamp(endField[0], sep)
	return start, end, ok1 && ok2
}

func parseStamp(s string, sep byte) (float64, bool) {
	if sep == ',' && strings.Contains(s, ".") {
		return 0, false
	}
	if sep == '.' && strings.Contains(s, ",") {
		return 0, false
	}
	s = strings.ReplaceAll(s, ",", ".")
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	sec, err3 := strconv.ParseFloat(parts[2], 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, false
	}
	return float64(h*3600+m*60) + sec, true
}
