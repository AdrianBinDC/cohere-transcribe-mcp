package cohere

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTranscribeMultipart(t *testing.T) {
	var sawModel, sawFile bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			t.Fatalf("path=%s", r.URL.Path)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		sawModel = r.FormValue("model") == "cohere-nano"
		_, hdr, err := r.FormFile("file")
		sawFile = err == nil && hdr != nil
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "hello world", "duration": 1.5, "language": "en"})
	}))
	defer srv.Close()

	f := filepath.Join(t.TempDir(), "a.wav")
	if err := os.WriteFile(f, []byte("RIFF"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Client{BaseURL: srv.URL, HTTPClient: srv.Client()}
	out, status, err := c.Transcribe(context.Background(), TranscribeRequest{FilePath: f, Model: "cohere-nano"})
	if err != nil {
		t.Fatal(err)
	}
	if status != 200 || !sawModel || !sawFile {
		t.Fatalf("status=%d model=%v file=%v", status, sawModel, sawFile)
	}
	if out.Text != "hello world" || out.Duration != 1.5 {
		t.Fatalf("out=%+v", out)
	}
}

func TestTranscribeUpstreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	f := filepath.Join(t.TempDir(), "a.wav")
	_ = os.WriteFile(f, []byte("x"), 0o600)
	c := &Client{BaseURL: srv.URL, HTTPClient: srv.Client()}
	_, status, err := c.Transcribe(context.Background(), TranscribeRequest{FilePath: f, Model: "cohere-nano"})
	if err == nil || status != 503 {
		t.Fatalf("status=%d err=%v", status, err)
	}
}

func TestTranscribeStreamingLargeFile(t *testing.T) {
	const payloadSize = 4 << 20 // 4 MiB
	payload := make([]byte, payloadSize)
	for i := range payload {
		payload[i] = byte(i*31 + 7)
	}
	f := filepath.Join(t.TempDir(), "large.wav")
	if err := os.WriteFile(f, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	readMultipart := func(t *testing.T, r *http.Request) ([]byte, map[string][]string) {
		t.Helper()
		mr, err := r.MultipartReader()
		if err != nil {
			t.Fatalf("MultipartReader: %v", err)
		}
		var fileBytes []byte
		fields := make(map[string][]string)
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("NextPart: %v", err)
			}
			b, err := io.ReadAll(part)
			if err != nil {
				t.Fatalf("ReadAll(%s): %v", part.FormName(), err)
			}
			if part.FormName() == "file" {
				fileBytes = b
			} else {
				fields[part.FormName()] = append(fields[part.FormName()], string(b))
			}
		}
		return fileBytes, fields
	}

	t.Run("Transcribe", func(t *testing.T) {
		var gotFile []byte
		var gotFields map[string][]string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotFile, gotFields = readMultipart(t, r)
			_ = json.NewEncoder(w).Encode(map[string]any{"text": "streamed ok", "duration": 12.3, "language": "en"})
		}))
		defer srv.Close()

		c := &Client{BaseURL: srv.URL, HTTPClient: srv.Client()}
		out, status, err := c.Transcribe(context.Background(), TranscribeRequest{
			FilePath:       f,
			Model:          "cohere-nano",
			Language:       "en",
			TranscriptMode: "verbatim",
		})
		if err != nil {
			t.Fatal(err)
		}
		if status != http.StatusOK || out.Text != "streamed ok" {
			t.Fatalf("status=%d out=%+v", status, out)
		}
		if !bytes.Equal(gotFile, payload) {
			t.Fatalf("uploaded file mismatch: got %d bytes, want %d", len(gotFile), len(payload))
		}
		if got := strings.Join(gotFields["model"], ","); got != "cohere-nano" {
			t.Fatalf("model=%q", got)
		}
		if got := strings.Join(gotFields["language"], ","); got != "en" {
			t.Fatalf("language=%q", got)
		}
		if got := strings.Join(gotFields["transcript_mode"], ","); got != "verbatim" {
			t.Fatalf("transcript_mode=%q", got)
		}
	})

	t.Run("TranscribeVerbose", func(t *testing.T) {
		var gotFile []byte
		var gotFields map[string][]string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotFile, gotFields = readMultipart(t, r)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"text":     "verbose ok",
				"duration": 12.3,
				"language": "en",
				"words":    []map[string]any{{"word": "verbose", "start": 0.0, "end": 0.5}},
			})
		}))
		defer srv.Close()

		c := &Client{BaseURL: srv.URL, HTTPClient: srv.Client()}
		out, err := c.TranscribeVerbose(context.Background(), TranscribeRequest{
			FilePath:       f,
			Model:          "cohere-nano",
			Language:       "en",
			TranscriptMode: "verbatim",
		})
		if err != nil {
			t.Fatal(err)
		}
		if out.Text != "verbose ok" || len(out.Words) != 1 {
			t.Fatalf("out=%+v", out)
		}
		if !bytes.Equal(gotFile, payload) {
			t.Fatalf("uploaded file mismatch: got %d bytes, want %d", len(gotFile), len(payload))
		}
		if got := strings.Join(gotFields["response_format"], ","); got != "verbose_json" {
			t.Fatalf("response_format=%q", got)
		}
		if got := strings.Join(gotFields["timestamp_granularities[]"], ","); got != "word" {
			t.Fatalf("timestamp_granularities[]=%q", got)
		}
		if got := strings.Join(gotFields["language"], ","); got != "en" {
			t.Fatalf("language=%q", got)
		}
		if got := strings.Join(gotFields["transcript_mode"], ","); got != "verbatim" {
			t.Fatalf("transcript_mode=%q", got)
		}
	})
}

func TestTranscribeContextCanceled(t *testing.T) {
	f := filepath.Join(t.TempDir(), "big.wav")
	if err := os.WriteFile(f, bytes.Repeat([]byte("A"), 2<<20), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("CanceledBeforeRequest", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			t.Error("server should not be called when context is already canceled")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		c := &Client{BaseURL: srv.URL, HTTPClient: srv.Client()}
		_, _, err := c.Transcribe(ctx, TranscribeRequest{FilePath: f, Model: "cohere-nano"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})

	t.Run("CanceledMidUpload", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			// Read just a small prefix so the writer goroutine is actively streaming,
			// then stall until the client cancels or the test releases the handler.
			buf := make([]byte, 1024)
			_, _ = r.Body.Read(buf)
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()
		defer close(release)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		errCh := make(chan error, 1)
		go func() {
			c := &Client{BaseURL: srv.URL, HTTPClient: srv.Client()}
			_, _, err := c.Transcribe(ctx, TranscribeRequest{FilePath: f, Model: "cohere-nano"})
			errCh <- err
		}()

		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for server to receive upload start")
		}
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Transcribe to return after cancel")
		}
	})
}

func TestTranscribePrivacyMarkerNotLeaked(t *testing.T) {
	const marker = "SECRET-MARKER"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(marker))
	}))
	defer srv.Close()
	f := filepath.Join(t.TempDir(), "a.wav")
	_ = os.WriteFile(f, []byte("x"), 0o600)
	var buf bytes.Buffer
	c := &Client{BaseURL: srv.URL, HTTPClient: srv.Client(), Log: slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	_, status, err := c.Transcribe(context.Background(), TranscribeRequest{FilePath: f, Model: "cohere-nano"})
	if err == nil || status != 503 {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if strings.Contains(err.Error(), marker) || strings.Contains(buf.String(), marker) || strings.Contains(buf.String(), srv.URL) {
		t.Fatalf("marker/URL leaked: err=%v logs=%s", err, buf.String())
	}
	if !strings.Contains(buf.String(), `"status":503`) || !strings.Contains(buf.String(), `"body_bytes"`) {
		t.Fatalf("expected status/body_bytes in warn, got %s", buf.String())
	}
	// Unreachable: closed server must yield a sanitized error that still unwraps.
	c2 := &Client{BaseURL: srv.URL, HTTPClient: srv.Client(), Log: slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	srv.Close()
	_, _, err = c2.Transcribe(context.Background(), TranscribeRequest{FilePath: f, Model: "cohere-nano"})
	if err == nil || strings.Contains(err.Error(), srv.URL) {
		t.Fatalf("unreachable error leaked URL: %v", err)
	}
	var ue *url.Error
	if !errors.As(err, &ue) {
		t.Fatalf("expected errors.As to *url.Error, got %T %v", err, err)
	}
}
