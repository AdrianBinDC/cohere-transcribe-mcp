package logging

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os/exec"
	"strings"
	"testing"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/source"
)

func TestShortHash(t *testing.T) {
	cases := []struct{ in, want string }{
		{"1234567890123", "123456789012"},
		{"123456789012", "123456789012"},
		{"12345678901", "12345678901"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := ShortHash(tc.in); got != tc.want {
			t.Fatalf("ShortHash(%q)=%q want %q", tc.in, got, tc.want)
		}
	}
}

func TestSlow(t *testing.T) {
	if Slow(SlowLeafWarnMs - 1) {
		t.Fatal("below threshold must not be slow")
	}
	if !Slow(SlowLeafWarnMs) {
		t.Fatal("at threshold must be slow")
	}
}

func TestErrKind(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"not found", source.ErrSourceNotFound, "source_not_found"},
		{"path denied", fmt.Errorf("%w", source.ErrPathDenied), "path_denied"},
		{"unavailable", source.ErrSourceUnavailable, "source_unavailable"},
		{"url blocked", source.ErrURLBlocked, "url_blocked"},
		{"canceled", context.Canceled, "canceled"},
		{"deadline", fmt.Errorf("%w", context.DeadlineExceeded), "timeout"},
		{"url error", &url.Error{Op: "Get", URL: "https://example.com/secret", Err: errors.New("boom")}, "transport"},
		{"exec exit", &exec.ExitError{}, "exit_error"},
		{"unknown", errors.New("boom"), "error"},
	}
	for _, tc := range cases {
		if got := ErrKind(tc.err); got != tc.want {
			t.Fatalf("%s: ErrKind=%q want %q", tc.name, got, tc.want)
		}
	}
}

func TestNewWithWriterJSONDebug(t *testing.T) {
	var buf bytes.Buffer
	log := NewWithWriter(&buf, slog.LevelDebug, "json")
	log.Debug("hello")
	if !strings.Contains(buf.String(), `"level":"DEBUG"`) {
		t.Fatalf("expected JSON DEBUG record, got %s", buf.String())
	}
}

func TestNewWithWriterTextDebug(t *testing.T) {
	var buf bytes.Buffer
	log := NewWithWriter(&buf, slog.LevelDebug, "text")
	log.Debug("hello")
	if !strings.Contains(buf.String(), "level=DEBUG") {
		t.Fatalf("expected text DEBUG record, got %s", buf.String())
	}
}

func TestNewWithWriterWarnSuppressesInfo(t *testing.T) {
	var buf bytes.Buffer
	log := NewWithWriter(&buf, slog.LevelWarn, "json")
	log.Info("hidden")
	if buf.Len() != 0 {
		t.Fatalf("expected no output at Warn, got %s", buf.String())
	}
	log.Warn("shown")
	if !strings.Contains(buf.String(), `"level":"WARN"`) {
		t.Fatalf("expected WARN record, got %s", buf.String())
	}
}

func TestNewWithWriterUnknownFormatFallsBackToJSON(t *testing.T) {
	var buf bytes.Buffer
	log := NewWithWriter(&buf, slog.LevelDebug, "bogus")
	log.Debug("hello")
	if !strings.Contains(buf.String(), `"level":"DEBUG"`) {
		t.Fatalf("expected JSON fallback, got %s", buf.String())
	}
}

func TestWithRequestNilDefaults(t *testing.T) {
	log := WithRequest(nil, "req-1", "transcribe")
	if log == nil {
		t.Fatal("expected non-nil logger")
	}
	var buf bytes.Buffer
	log = NewWithWriter(&buf, slog.LevelDebug, "json").With("request_id", "req-1", "tool", "transcribe")
	log.Info("x")
	if !strings.Contains(buf.String(), `"request_id":"req-1"`) || !strings.Contains(buf.String(), `"tool":"transcribe"`) {
		t.Fatalf("expected request attrs, got %s", buf.String())
	}
}
