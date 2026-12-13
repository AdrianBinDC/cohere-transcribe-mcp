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

func TestMCPToolListMetadata(t *testing.T) {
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
				Name         string         `json:"name"`
				Title        string         `json:"title"`
				Annotations  map[string]any `json:"annotations"`
				OutputSchema map[string]any `json:"outputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json: %v (body=%s)", err, rr.Body.String())
	}

	wantTitles := map[string]string{
		"transcribe": "Transcribe audio",
		"captions":   "Build captions",
		"clip":       "Extract audio clip",
		"digest":     "Digest audio",
		"lookup":     "Lookup cached audio",
	}
	wantReadOnly := map[string]bool{
		"transcribe": true,
		"captions":   true,
		"clip":       false,
		"digest":     false,
		"lookup":     true,
	}
	wantOpenWorld := map[string]bool{
		"transcribe": true,
		"captions":   true,
		"clip":       true,
		"digest":     true,
		"lookup":     false,
	}

	found := map[string]bool{}
	for _, tool := range resp.Result.Tools {
		found[tool.Name] = true
		if tool.Title != wantTitles[tool.Name] {
			t.Errorf("tool %q title=%q want %q", tool.Name, tool.Title, wantTitles[tool.Name])
		}
		if tool.Annotations == nil {
			t.Fatalf("tool %q missing annotations", tool.Name)
		}
		if ro, ok := tool.Annotations["readOnlyHint"].(bool); !ok || ro != wantReadOnly[tool.Name] {
			t.Errorf("tool %q readOnlyHint=%v want %v", tool.Name, tool.Annotations["readOnlyHint"], wantReadOnly[tool.Name])
		}
		if idem, ok := tool.Annotations["idempotentHint"].(bool); !ok || !idem {
			t.Errorf("tool %q idempotentHint=%v want true", tool.Name, tool.Annotations["idempotentHint"])
		}
		if ow, ok := tool.Annotations["openWorldHint"].(bool); !ok || ow != wantOpenWorld[tool.Name] {
			t.Errorf("tool %q openWorldHint=%v want %v", tool.Name, tool.Annotations["openWorldHint"], wantOpenWorld[tool.Name])
		}
		if tool.OutputSchema == nil {
			t.Fatalf("tool %q missing outputSchema", tool.Name)
		}
		if tool.OutputSchema["type"] != "object" {
			t.Errorf("tool %q outputSchema.type=%v want object", tool.Name, tool.OutputSchema["type"])
		}
		props, ok := tool.OutputSchema["properties"].(map[string]any)
		if !ok || len(props) == 0 {
			t.Errorf("tool %q outputSchema.properties missing or empty", tool.Name)
		}
		switch tool.Name {
		case "transcribe":
			if props["text"] == nil || props["duration_seconds"] == nil {
				t.Errorf("transcribe outputSchema missing text/duration_seconds: %#v", props)
			}
		case "captions":
			if props["srt"] == nil || props["vtt"] == nil {
				t.Errorf("captions outputSchema missing srt/vtt: %#v", props)
			}
		case "digest":
			if props["full_summary"] == nil || props["audio_path"] == nil {
				t.Errorf("digest outputSchema missing full_summary/audio_path: %#v", props)
			}
		case "clip":
			if props["audio_path"] == nil || props["clip_text"] == nil {
				t.Errorf("clip outputSchema missing audio_path/clip_text: %#v", props)
			}
		case "lookup":
			if props["matches"] == nil || props["count"] == nil {
				t.Errorf("lookup outputSchema missing matches/count: %#v", props)
			}
		}
	}
	for _, want := range []string{"transcribe", "captions", "digest", "clip", "lookup"} {
		if !found[want] {
			t.Fatalf("missing tool %q in %#v", want, resp.Result.Tools)
		}
	}
}

func TestMCPOriginProtection(t *testing.T) {
	cfg := config.Config{
		Listen:                ":0",
		Model:                 "cohere-nano",
		BaseURL:               "http://asr:8000",
		MaxInFlight:           1,
		HTTPTimeout:           time.Minute,
		AllowedOrigins:        []string{"https://trusted.example"},
		SummarizerBaseURL:     "http://127.0.0.1:8000",
		DigestAudioDir:        t.TempDir(),
		DigestAudioTTLMinutes: 30,
	}
	s := New(cfg, slog.Default())
	discover := []byte(`{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"test","version":"0"},"io.modelcontextprotocol/clientCapabilities":{}}}}`)

	post := func(origin, host string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(discover))
		req.Host = host
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", "server/discover")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
		return rr
	}

	t.Run("missing origin allowed", func(t *testing.T) {
		rr := post("", "127.0.0.1:8084")
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
	})
	t.Run("foreign origin forbidden", func(t *testing.T) {
		rr := post("https://evil.example", "127.0.0.1:8084")
		if rr.Code != http.StatusForbidden {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
	})
	t.Run("same origin allowed", func(t *testing.T) {
		rr := post("http://127.0.0.1:8084", "127.0.0.1:8084")
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
	})
	t.Run("trusted origin allowed", func(t *testing.T) {
		rr := post("https://trusted.example", "127.0.0.1:8084")
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
	})
	t.Run("healthz ignores origin", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		req.Header.Set("Origin", "https://evil.example")
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d", rr.Code)
		}
	})
}
