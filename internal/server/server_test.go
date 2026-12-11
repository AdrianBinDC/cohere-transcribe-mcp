package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/config"
)

func TestHealthz(t *testing.T) {
	cfg := config.Config{
		Listen:      ":0",
		Model:       "cohere-nano",
		BaseURL:     "http://asr:8000",
		MaxInFlight: 1,
		HTTPTimeout: time.Minute,
	}
	s := New(cfg, slog.Default())
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("json: %v", err)
	}
	if body["ok"] != true || body["mcp"] != "/mcp" {
		t.Fatalf("body=%v", body)
	}
}

func TestMCPRegistersDigestTool(t *testing.T) {
	cfg := config.Config{
		Listen:                ":0",
		Model:                 "cohere-nano",
		BaseURL:               "http://asr:8000",
		MaxInFlight:           1,
		HTTPTimeout:           time.Minute,
		SummarizerBaseURL:     "http://127.0.0.1:8000",
		DigestAudioDir:        t.TempDir(),
		DigestAudioTTLMinutes: 30,
	}
	s := New(cfg, slog.Default())

	rpc := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(rpc))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json: %v (body=%s)", err, rr.Body.String())
	}
	found := map[string]bool{}
	for _, tool := range resp.Result.Tools {
		found[tool.Name] = true
	}
	for _, want := range []string{"transcribe", "captions", "digest", "clip", "lookup"} {
		if !found[want] {
			t.Fatalf("missing tool %q in %#v", want, resp.Result.Tools)
		}
	}
}
