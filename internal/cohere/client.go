// Package cohere talks to a vLLM OpenAI-compatible transcriptions endpoint.
package cohere

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/logging"
)

// Client POSTs multipart audio to /v1/audio/transcriptions.
type Client struct {
	BaseURL    string
	HTTPClient *http.Client
	Log        *slog.Logger
}

func (c *Client) logger() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

type unreachableError struct{ err error }

func (e *unreachableError) Error() string {
	return "transcribe: upstream unreachable: " + logging.ErrKind(e.err)
}

func (e *unreachableError) Unwrap() error { return e.err }

// TranscribeRequest is one upstream transcription call.
type TranscribeRequest struct {
	FilePath       string
	Model          string
	Language       string
	TranscriptMode string
}

// TranscribeResult is the upstream JSON body we care about.
type TranscribeResult struct {
	Text     string  `json:"text"`
	Language string  `json:"language"`
	Duration float64 `json:"duration"`
}

// Transcribe uploads a file and returns transcript text.
func (c *Client) Transcribe(ctx context.Context, req TranscribeRequest) (*TranscribeResult, int, error) {
	raw, status, err := c.postMultipart(ctx, req, nil, 2<<20)
	if err != nil {
		return nil, status, err
	}
	var out TranscribeResult
	if err := json.Unmarshal(raw, &out); err != nil {
		// Some servers return plain text.
		text := strings.TrimSpace(string(raw))
		if text == "" {
			return nil, status, fmt.Errorf("transcribe: decode: %w", err)
		}
		return &TranscribeResult{Text: text}, status, nil
	}
	return &out, status, nil
}

// VerboseResult is the verbose_json upstream response with word timestamps.
type VerboseResult struct {
	Text     string          `json:"text"`
	Language string          `json:"language"`
	Duration float64         `json:"duration"`
	Words    []captions.Word `json:"words"`
}

// TranscribeWords uploads audio and returns word timestamps.
func (c *Client) TranscribeWords(ctx context.Context, req TranscribeRequest) ([]captions.Word, error) {
	res, err := c.TranscribeVerbose(ctx, req)
	if err != nil {
		return nil, err
	}
	return res.Words, nil
}

// TranscribeVerbose uploads audio with verbose_json and word timestamps.
func (c *Client) TranscribeVerbose(ctx context.Context, req TranscribeRequest) (*VerboseResult, error) {
	raw, _, err := c.postMultipart(ctx, req, [][2]string{
		{"response_format", "verbose_json"},
		{"timestamp_granularities[]", "word"},
	}, 32<<20)
	if err != nil {
		return nil, err
	}
	var out VerboseResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("transcribe: decode words: %w", err)
	}
	return &out, nil
}

// postMultipart streams req.FilePath and form fields over an io.Pipe to /v1/audio/transcriptions.
func (c *Client) postMultipart(ctx context.Context, req TranscribeRequest, extraFields [][2]string, maxRespBytes int64) ([]byte, int, error) {
	if c.BaseURL == "" {
		return nil, 0, fmt.Errorf("transcribe: empty BaseURL")
	}
	if req.Model == "" {
		return nil, 0, fmt.Errorf("transcribe: empty model")
	}

	f, err := os.Open(req.FilePath)
	if err != nil {
		return nil, 0, fmt.Errorf("transcribe: open: %w", err)
	}

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	contentType := mw.FormDataContentType()

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = f.Close() }()

		part, err := mw.CreateFormFile("file", filepath.Base(req.FilePath))
		if err != nil {
			_ = pw.CloseWithError(fmt.Errorf("transcribe: form file: %w", err))
			return
		}
		if _, err := io.Copy(part, f); err != nil {
			_ = pw.CloseWithError(fmt.Errorf("transcribe: copy: %w", err))
			return
		}
		if err := mw.WriteField("model", req.Model); err != nil {
			_ = pw.CloseWithError(fmt.Errorf("transcribe: field model: %w", err))
			return
		}
		if req.Language != "" {
			if err := mw.WriteField("language", req.Language); err != nil {
				_ = pw.CloseWithError(fmt.Errorf("transcribe: field language: %w", err))
				return
			}
		}
		if req.TranscriptMode != "" {
			if err := mw.WriteField("transcript_mode", req.TranscriptMode); err != nil {
				_ = pw.CloseWithError(fmt.Errorf("transcribe: field transcript_mode: %w", err))
				return
			}
		}
		for _, kv := range extraFields {
			if err := mw.WriteField(kv[0], kv[1]); err != nil {
				_ = pw.CloseWithError(fmt.Errorf("transcribe: field %s: %w", kv[0], err))
				return
			}
		}
		if err := mw.Close(); err != nil {
			_ = pw.CloseWithError(fmt.Errorf("transcribe: multipart: %w", err))
			return
		}
		_ = pw.Close()
	}()
	defer func() {
		_ = pr.Close()
		<-done
	}()

	url := strings.TrimRight(c.BaseURL, "/") + "/v1/audio/transcriptions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, pr)
	if err != nil {
		return nil, 0, fmt.Errorf("transcribe: %w", err)
	}
	httpReq.Header.Set("Content-Type", contentType)

	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	verbose := false
	for _, kv := range extraFields {
		if kv[0] == "response_format" {
			verbose = true
		}
	}
	doStart := time.Now()
	resp, err := client.Do(httpReq)
	doMs := time.Since(doStart).Milliseconds()
	_ = pr.Close()
	if err != nil {
		c.logger().Warn("cohere transcribe", "model", req.Model, "verbose", verbose, "duration_ms", doMs, "error_kind", logging.ErrKind(err))
		return nil, 0, &unreachableError{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.logger().Warn("cohere transcribe", "model", req.Model, "verbose", verbose, "status", resp.StatusCode, "body_bytes", len(raw), "duration_ms", doMs, "error_kind", "upstream_status")
		return nil, resp.StatusCode, fmt.Errorf("transcribe: upstream status %d (body_bytes=%d)", resp.StatusCode, len(raw))
	}
	c.logger().Debug("cohere transcribe", "model", req.Model, "verbose", verbose, "status", resp.StatusCode, "duration_ms", doMs, "body_bytes", len(raw))
	return raw, resp.StatusCode, nil
}
