// Package cohere talks to a vLLM OpenAI-compatible transcriptions endpoint.
package cohere

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/captions"
)

// Client POSTs multipart audio to /v1/audio/transcriptions.
type Client struct {
	BaseURL    string
	HTTPClient *http.Client
}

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
	if c.BaseURL == "" {
		return nil, 0, fmt.Errorf("transcribe: empty BaseURL")
	}
	if req.Model == "" {
		return nil, 0, fmt.Errorf("transcribe: empty model")
	}

	body := &bytes.Buffer{}
	w := multipart.NewWriter(body)
	f, err := os.Open(req.FilePath)
	if err != nil {
		return nil, 0, fmt.Errorf("transcribe: open: %w", err)
	}
	defer func() { _ = f.Close() }()

	part, err := w.CreateFormFile("file", filepath.Base(req.FilePath))
	if err != nil {
		return nil, 0, fmt.Errorf("transcribe: form file: %w", err)
	}
	if _, err := io.Copy(part, f); err != nil {
		return nil, 0, fmt.Errorf("transcribe: copy: %w", err)
	}
	_ = w.WriteField("model", req.Model)
	if req.Language != "" {
		_ = w.WriteField("language", req.Language)
	}
	if req.TranscriptMode != "" {
		_ = w.WriteField("transcript_mode", req.TranscriptMode)
	}
	if err := w.Close(); err != nil {
		return nil, 0, fmt.Errorf("transcribe: multipart: %w", err)
	}

	url := strings.TrimRight(c.BaseURL, "/") + "/v1/audio/transcriptions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, body)
	if err != nil {
		return nil, 0, fmt.Errorf("transcribe: %w", err)
	}
	httpReq.Header.Set("Content-Type", w.FormDataContentType())

	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, 0, fmt.Errorf("transcribe: upstream unreachable at %s — is asr ready? (%w)", c.BaseURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.StatusCode, fmt.Errorf("transcribe: upstream %d from %s (body=%s)", resp.StatusCode, c.BaseURL, truncate(string(raw), 200))
	}
	var out TranscribeResult
	if err := json.Unmarshal(raw, &out); err != nil {
		// Some servers return plain text.
		text := strings.TrimSpace(string(raw))
		if text == "" {
			return nil, resp.StatusCode, fmt.Errorf("transcribe: decode: %w", err)
		}
		return &TranscribeResult{Text: text}, resp.StatusCode, nil
	}
	return &out, resp.StatusCode, nil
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
	if c.BaseURL == "" {
		return nil, fmt.Errorf("transcribe: empty BaseURL")
	}
	if req.Model == "" {
		return nil, fmt.Errorf("transcribe: empty model")
	}

	body := &bytes.Buffer{}
	w := multipart.NewWriter(body)
	f, err := os.Open(req.FilePath)
	if err != nil {
		return nil, fmt.Errorf("transcribe: open: %w", err)
	}
	defer func() { _ = f.Close() }()

	part, err := w.CreateFormFile("file", filepath.Base(req.FilePath))
	if err != nil {
		return nil, fmt.Errorf("transcribe: form file: %w", err)
	}
	if _, err := io.Copy(part, f); err != nil {
		return nil, fmt.Errorf("transcribe: copy: %w", err)
	}
	_ = w.WriteField("model", req.Model)
	if req.Language != "" {
		_ = w.WriteField("language", req.Language)
	}
	if req.TranscriptMode != "" {
		_ = w.WriteField("transcript_mode", req.TranscriptMode)
	}
	_ = w.WriteField("response_format", "verbose_json")
	_ = w.WriteField("timestamp_granularities[]", "word")
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("transcribe: multipart: %w", err)
	}

	url := strings.TrimRight(c.BaseURL, "/") + "/v1/audio/transcriptions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, body)
	if err != nil {
		return nil, fmt.Errorf("transcribe: %w", err)
	}
	httpReq.Header.Set("Content-Type", w.FormDataContentType())

	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("transcribe: upstream unreachable at %s — is asr ready? (%w)", c.BaseURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("transcribe: upstream %d from %s (body=%s)", resp.StatusCode, c.BaseURL, truncate(string(raw), 200))
	}
	var out VerboseResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("transcribe: decode words: %w", err)
	}
	return &out, nil
}

func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
