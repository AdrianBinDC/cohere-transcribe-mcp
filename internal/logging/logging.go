// Package logging provides shared, privacy-preserving slog helpers.
package logging

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/source"
)

// SlowLeafWarnMs is the duration threshold (ms) at which a leaf operation
// is considered slow and worth a debug/warn record.
const SlowLeafWarnMs int64 = 1500

// Slow reports whether durationMs meets or exceeds SlowLeafWarnMs.
func Slow(durationMs int64) bool { return durationMs >= SlowLeafWarnMs }

// New returns a logger writing JSON or text to os.Stdout.
func New(level slog.Level, format string) *slog.Logger {
	return NewWithWriter(os.Stdout, level, format)
}

// NewWithWriter returns a logger writing to w. Unknown formats fall back
// to JSON; callers validate via config.
func NewWithWriter(w io.Writer, level slog.Level, format string) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level, AddSource: false}
	if format == "text" {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}

// ShortHash returns the first 12 characters of h, or h whole if shorter.
func ShortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// WithRequest binds request_id and tool to log, defaulting to slog.Default()
// when log is nil.
func WithRequest(log *slog.Logger, requestID, tool string) *slog.Logger {
	if log == nil {
		log = slog.Default()
	}
	return log.With("request_id", requestID, "tool", tool)
}

// ErrKind classifies err into a stable, privacy-safe kind string.
// It never embeds err.Error().
func ErrKind(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, source.ErrSourceNotFound):
		return "source_not_found"
	case errors.Is(err, source.ErrPathDenied):
		return "path_denied"
	case errors.Is(err, source.ErrSourceUnavailable):
		return "source_unavailable"
	case errors.Is(err, source.ErrURLBlocked):
		return "url_blocked"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return "transport"
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return "exit_error"
	}
	return "error"
}
