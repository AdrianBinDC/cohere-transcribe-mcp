package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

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

// TestMCPToolsListLegacyCompat intentionally omits MCP-Protocol-Version / Mcp-Method
// and request _meta. Kept as a regression check that older clients still get tool
// metadata; prefer TestMCPProtocol20260728 for header/meta conformance.
func TestMCPToolsListLegacyCompat(t *testing.T) {
	s := New(testServerConfig(t), slog.Default())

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

func testServerConfig(t *testing.T) config.Config {
	t.Helper()
	return config.Config{
		Listen:                ":0",
		Model:                 "cohere-nano",
		BaseURL:               "http://asr:8000",
		MaxInFlight:           1,
		HTTPTimeout:           time.Minute,
		SummarizerBaseURL:     "http://127.0.0.1:8000",
		DigestAudioDir:        t.TempDir(),
		DigestAudioTTLMinutes: 30,
		// Prefer JSON in unit tests for easy body parsing; production defaults to SSE.
		JSONResponse: true,
	}
}

func mcpRPC(t *testing.T, id int, method string, params map[string]any) []byte {
	t.Helper()
	if params == nil {
		params = mcpMetaParams(nil)
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func postMCP(t *testing.T, h http.Handler, body []byte, method, name string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2026-07-28")
	if method != "" {
		req.Header.Set("Mcp-Method", method)
	}
	if name != "" {
		req.Header.Set("Mcp-Name", name)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestMCPStreamableSSEDefault(t *testing.T) {
	cfg := testServerConfig(t)
	cfg.JSONResponse = false
	s := New(cfg, slog.Default())
	rr := postMCP(t, s.Handler(), mcpRPC(t, 1, "tools/list", nil), "tools/list", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	ct := rr.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type=%q want text/event-stream (SSE)", ct)
	}
	if !bytes.Contains(rr.Body.Bytes(), []byte(`"tools"`)) {
		t.Fatalf("SSE body missing tools payload: %s", rr.Body.String())
	}
}

// TestMCPProtocol20260728 covers Streamable HTTP 2026-07-28 request metadata:
// protocol headers, params._meta, resultType, and header-mismatch rejection.
func TestMCPProtocol20260728(t *testing.T) {
	s := New(testServerConfig(t), slog.Default())
	h := s.Handler()

	t.Run("discover", func(t *testing.T) {
		rr := postMCP(t, h, mcpRPC(t, 1, "server/discover", nil), "server/discover", "")
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		var resp struct {
			Result struct {
				ResultType        string         `json:"resultType"`
				SupportedVersions []string       `json:"supportedVersions"`
				TTLMs             int            `json:"ttlMs"`
				Meta              map[string]any `json:"_meta"`
			} `json:"result"`
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("json: %v body=%s", err, rr.Body.String())
		}
		if resp.Error != nil {
			t.Fatalf("error: %+v", resp.Error)
		}
		if resp.Result.ResultType != "complete" {
			t.Fatalf("resultType=%q want complete", resp.Result.ResultType)
		}
		if resp.Result.TTLMs <= 0 {
			t.Fatalf("ttlMs=%d want > 0", resp.Result.TTLMs)
		}
		foundVersion := false
		for _, v := range resp.Result.SupportedVersions {
			if v == "2026-07-28" {
				foundVersion = true
				break
			}
		}
		if !foundVersion {
			t.Fatalf("supportedVersions missing 2026-07-28: %#v", resp.Result.SupportedVersions)
		}
		info, _ := resp.Result.Meta["io.modelcontextprotocol/serverInfo"].(map[string]any)
		if name, _ := info["name"].(string); name != "cohere-transcribe-mcp" {
			t.Fatalf("serverInfo.name=%v body=%s", info["name"], rr.Body.String())
		}
	})

	t.Run("tools_list", func(t *testing.T) {
		rr := postMCP(t, h, mcpRPC(t, 2, "tools/list", nil), "tools/list", "")
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		var resp struct {
			Result struct {
				ResultType string `json:"resultType"`
				TTLMs      int    `json:"ttlMs"`
				Tools      []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"result"`
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("json: %v body=%s", err, rr.Body.String())
		}
		if resp.Error != nil {
			t.Fatalf("error: %+v", resp.Error)
		}
		if resp.Result.ResultType != "complete" {
			t.Fatalf("resultType=%q want complete", resp.Result.ResultType)
		}
		if resp.Result.TTLMs <= 0 {
			t.Fatalf("ttlMs=%d want > 0", resp.Result.TTLMs)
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
	})

	t.Run("header_mismatch", func(t *testing.T) {
		// Body says tools/list; Mcp-Method says tools/call → -32020.
		rr := postMCP(t, h, mcpRPC(t, 3, "tools/list", nil), "tools/call", "lookup")
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("status=%d want 400 body=%s", rr.Code, rr.Body.String())
		}
		var resp struct {
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("json: %v body=%s", err, rr.Body.String())
		}
		if resp.Error == nil {
			t.Fatalf("expected JSON-RPC error, body=%s", rr.Body.String())
		}
		if resp.Error.Code != -32020 {
			t.Fatalf("error code=%d want -32020 body=%s", resp.Error.Code, rr.Body.String())
		}
		if !strings.Contains(resp.Error.Message, "Mcp-Method") {
			t.Fatalf("error message=%q want Mcp-Method mismatch", resp.Error.Message)
		}
	})
}

func TestMCPDiscoverSkillsExtension(t *testing.T) {
	s := New(testServerConfig(t), slog.Default())
	rpc := []byte(`{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"test","version":"0"},"io.modelcontextprotocol/clientCapabilities":{}}}}`)
	rr := postMCP(t, s.Handler(), rpc, "server/discover", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Result struct {
			TTLMs        int    `json:"ttlMs"`
			CacheScope   string `json:"cacheScope"`
			Capabilities struct {
				Resources  map[string]any `json:"resources"`
				Extensions map[string]any `json:"extensions"`
				Tools      map[string]any `json:"tools"`
				Logging    any            `json:"logging"`
			} `json:"capabilities"`
			Meta map[string]any `json:"_meta"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json: %v body=%s", err, rr.Body.String())
	}
	if resp.Result.TTLMs <= 0 {
		t.Fatalf("discover ttlMs=%d want > 0 body=%s", resp.Result.TTLMs, rr.Body.String())
	}
	if resp.Result.CacheScope != "public" {
		t.Fatalf("discover cacheScope=%q want public", resp.Result.CacheScope)
	}
	if resp.Result.Capabilities.Resources == nil {
		t.Fatalf("missing resources capability: %s", rr.Body.String())
	}
	if _, ok := resp.Result.Capabilities.Extensions["io.modelcontextprotocol/skills"]; !ok {
		t.Fatalf("missing skills extension: %s", rr.Body.String())
	}
	if resp.Result.Capabilities.Logging != nil {
		t.Fatalf("logging capability should be absent: %#v", resp.Result.Capabilities.Logging)
	}
	if lc, _ := resp.Result.Capabilities.Tools["listChanged"].(bool); lc {
		t.Fatalf("tools.listChanged=%v want false body=%s", resp.Result.Capabilities.Tools["listChanged"], rr.Body.String())
	}
	info, _ := resp.Result.Meta["io.modelcontextprotocol/serverInfo"].(map[string]any)
	if title, _ := info["title"].(string); title != "Cohere Transcribe MCP" {
		t.Fatalf("serverInfo.title=%v body=%s", info["title"], rr.Body.String())
	}
}

func TestMCPToolsListCacheable(t *testing.T) {
	s := New(testServerConfig(t), slog.Default())
	rpc, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
		"params":  mcpMetaParams(nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	rr := postMCP(t, s.Handler(), rpc, "tools/list", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Result struct {
			TTLMs      int    `json:"ttlMs"`
			CacheScope string `json:"cacheScope"`
			Tools      []any  `json:"tools"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json: %v body=%s", err, rr.Body.String())
	}
	if resp.Error != nil {
		t.Fatalf("error: %+v body=%s", resp.Error, rr.Body.String())
	}
	if resp.Result.TTLMs <= 0 {
		t.Fatalf("tools/list ttlMs=%d want > 0 body=%s", resp.Result.TTLMs, rr.Body.String())
	}
	if resp.Result.CacheScope != "public" {
		t.Fatalf("tools/list cacheScope=%q want public", resp.Result.CacheScope)
	}
	if len(resp.Result.Tools) == 0 {
		t.Fatalf("tools/list returned no tools: %s", rr.Body.String())
	}
}

func mcpMetaParams(extra map[string]any) map[string]any {
	params := map[string]any{
		"_meta": map[string]any{
			"io.modelcontextprotocol/protocolVersion": "2026-07-28",
			"io.modelcontextprotocol/clientInfo": map[string]any{
				"name":    "test",
				"version": "0",
			},
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		},
	}
	for k, v := range extra {
		params[k] = v
	}
	return params
}

func TestMCPSkillsListAndResourceRead(t *testing.T) {
	s := New(testServerConfig(t), slog.Default())

	listRPC, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "skills/list",
		"params":  mcpMetaParams(nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	rr := postMCP(t, s.Handler(), listRPC, "skills/list", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rr.Code, rr.Body.String())
	}
	var listResp struct {
		Result struct {
			ResultType string `json:"resultType"`
			Skills     []struct {
				URI         string         `json:"uri"`
				Frontmatter map[string]any `json:"frontmatter"`
				Resources   []struct {
					URI    string `json:"uri"`
					Digest string `json:"digest"`
					Size   int    `json:"size"`
				} `json:"resources"`
			} `json:"skills"`
			TTLMs      int    `json:"ttlMs"`
			CacheScope string `json:"cacheScope"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("list json: %v body=%s", err, rr.Body.String())
	}
	if listResp.Error != nil {
		t.Fatalf("list error: %+v body=%s", listResp.Error, rr.Body.String())
	}
	if listResp.Result.ResultType != "complete" {
		t.Fatalf("resultType=%q", listResp.Result.ResultType)
	}
	if listResp.Result.TTLMs <= 0 || listResp.Result.CacheScope != "public" {
		t.Fatalf("cache fields ttl=%d scope=%q", listResp.Result.TTLMs, listResp.Result.CacheScope)
	}
	if len(listResp.Result.Skills) < 1 {
		t.Fatalf("expected ≥1 skill: %s", rr.Body.String())
	}
	skill := listResp.Result.Skills[0]
	if skill.URI == "" || skill.Frontmatter["name"] == nil || skill.Frontmatter["description"] == nil {
		t.Fatalf("incomplete skill entry: %#v", skill)
	}
	if len(skill.Resources) < 1 {
		t.Fatalf("empty skill manifest: %#v", skill)
	}
	manifest := skill.Resources[0]

	readRPC, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "resources/read",
		"params":  mcpMetaParams(map[string]any{"uri": manifest.URI}),
	})
	if err != nil {
		t.Fatal(err)
	}
	rr = postMCP(t, s.Handler(), readRPC, "resources/read", manifest.URI)
	if rr.Code != http.StatusOK {
		t.Fatalf("read status=%d body=%s", rr.Code, rr.Body.String())
	}
	var readResp struct {
		Result struct {
			Contents []struct {
				URI  string `json:"uri"`
				Text string `json:"text"`
			} `json:"contents"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &readResp); err != nil {
		t.Fatalf("read json: %v body=%s", err, rr.Body.String())
	}
	if readResp.Error != nil {
		t.Fatalf("read error: %+v body=%s", readResp.Error, rr.Body.String())
	}
	if len(readResp.Result.Contents) != 1 {
		t.Fatalf("contents=%d body=%s", len(readResp.Result.Contents), rr.Body.String())
	}
	text := readResp.Result.Contents[0].Text
	if len(text) != manifest.Size {
		t.Fatalf("size mismatch read=%d manifest=%d", len(text), manifest.Size)
	}
	sum := sha256.Sum256([]byte(text))
	wantDigest := "sha256:" + hex.EncodeToString(sum[:])
	if wantDigest != manifest.Digest {
		t.Fatalf("digest mismatch got=%s want=%s", wantDigest, manifest.Digest)
	}
	if !strings.Contains(text, "name: cohere-transcribe") {
		t.Fatalf("SKILL.md missing expected frontmatter: %q", text[:min(120, len(text))])
	}

	getRPC, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "skills/get",
		"params":  mcpMetaParams(map[string]any{"uri": skill.URI}),
	})
	if err != nil {
		t.Fatal(err)
	}
	rr = postMCP(t, s.Handler(), getRPC, "skills/get", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("get status=%d body=%s", rr.Code, rr.Body.String())
	}
	var getResp struct {
		Result struct {
			Skill struct {
				URI string `json:"uri"`
			} `json:"skill"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &getResp); err != nil {
		t.Fatalf("get json: %v body=%s", err, rr.Body.String())
	}
	if getResp.Result.Skill.URI != skill.URI {
		t.Fatalf("get uri=%q want %q", getResp.Result.Skill.URI, skill.URI)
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
		JSONResponse:          true,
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

func TestMCPToolSourceContentHashValidation(t *testing.T) {
	s := New(testServerConfig(t), slog.Default())
	cases := []struct {
		name   string
		tool   string
		args   map[string]any
		substr string
	}{
		{name: "transcribe both", tool: "transcribe", args: map[string]any{"source": "a.mp3", "content_hash": "abc"}, substr: "either source or content_hash"},
		{name: "transcribe neither", tool: "transcribe", args: map[string]any{}, substr: "provide source or content_hash"},
		{name: "captions both", tool: "captions", args: map[string]any{"source": "a.mp3", "content_hash": "abc"}, substr: "either source or content_hash"},
		{name: "captions neither", tool: "captions", args: map[string]any{}, substr: "provide source or content_hash"},
		{name: "digest both", tool: "digest", args: map[string]any{"source": "a.mp3", "content_hash": "abc"}, substr: "either source or content_hash"},
		{name: "digest neither", tool: "digest", args: map[string]any{}, substr: "provide source or content_hash"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rpc := mcpRPC(t, 1, "tools/call", mcpMetaParams(map[string]any{
				"name":      tc.tool,
				"arguments": tc.args,
			}))
			rr := postMCP(t, s.Handler(), rpc, "tools/call", tc.tool)
			if rr.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			var resp struct {
				Result struct {
					IsError bool `json:"isError"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"result"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("json: %v body=%s", err, rr.Body.String())
			}
			if !resp.Result.IsError || len(resp.Result.Content) == 0 || !strings.Contains(resp.Result.Content[0].Text, tc.substr) {
				t.Fatalf("unexpected tool result: %+v", resp.Result)
			}
		})
	}
}

func TestMCPSSEProgressCaptionsAndClip(t *testing.T) {
	asrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"text":     "Hello there.",
			"duration": 2.0,
			"language": "en",
			"words": []map[string]any{
				{"word": "Hello", "start": 0.32, "end": 0.6},
				{"word": "there.", "start": 0.62, "end": 1.2},
			},
		})
	}))
	defer asrSrv.Close()

	sumSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		content := `{"first":0,"last":0,"reason":"Matches query."}`
		if len(body.Messages) > 1 && strings.Contains(body.Messages[1].Content, "candidate clip") {
			content = `{"match":true,"first":0,"last":0,"reason":"Verified."}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": content}}},
		})
	}))
	defer sumSrv.Close()

	wavPath := filepath.Join(t.TempDir(), "sample.wav")
	if err := os.WriteFile(wavPath, []byte("RIFF...."), 0o600); err != nil {
		t.Fatal(err)
	}

	newSSEServer := func() http.Handler {
		cfg := testServerConfig(t)
		cfg.JSONResponse = false
		cfg.BaseURL = asrSrv.URL
		cfg.SummarizerBaseURL = sumSrv.URL
		cfg.SummarizerModel = "local-llm"
		return New(cfg, slog.Default()).Handler()
	}

	type sseProgress struct {
		ProgressToken any     `json:"progressToken"`
		Progress      float64 `json:"progress"`
		Total         float64 `json:"total"`
		Message       string  `json:"message"`
	}
	parseSSE := func(t *testing.T, body string) ([]sseProgress, bool) {
		t.Helper()
		var progress []sseProgress
		var gotResult bool
		for _, line := range strings.Split(body, "\n") {
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload == "" {
				continue
			}
			var msg struct {
				ID     any             `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
				Result *struct {
					IsError bool `json:"isError"`
				} `json:"result"`
			}
			if err := json.Unmarshal([]byte(payload), &msg); err != nil {
				t.Fatalf("unmarshal SSE data %q: %v", payload, err)
			}
			if msg.Method == "notifications/progress" {
				var p sseProgress
				if err := json.Unmarshal(msg.Params, &p); err != nil {
					t.Fatalf("unmarshal progress params %s: %v", msg.Params, err)
				}
				progress = append(progress, p)
			}
			if msg.Result != nil {
				if msg.Result.IsError {
					t.Fatalf("tool returned error in SSE: %s", payload)
				}
				gotResult = true
			}
		}
		return progress, gotResult
	}

	callTool := func(t *testing.T, h http.Handler, tool string, args map[string]any, token string) ([]sseProgress, bool) {
		t.Helper()
		params := mcpMetaParams(map[string]any{
			"name":      tool,
			"arguments": args,
		})
		if token != "" {
			params["_meta"].(map[string]any)["progressToken"] = token
		}
		rr := postMCP(t, h, mcpRPC(t, 1, "tools/call", params), "tools/call", tool)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
			t.Fatalf("Content-Type=%q want text/event-stream", ct)
		}
		return parseSSE(t, rr.Body.String())
	}

	t.Run("captions with progressToken", func(t *testing.T) {
		events, ok := callTool(t, newSSEServer(), "captions", map[string]any{"source": wavPath}, "tok-cap")
		if !ok {
			t.Fatal("missing tool result in SSE stream")
		}
		if len(events) == 0 {
			t.Fatal("expected notifications/progress events, got 0")
		}
		for _, ev := range events {
			if ev.ProgressToken != "tok-cap" {
				t.Fatalf("progressToken=%v want tok-cap", ev.ProgressToken)
			}
		}
	})

	t.Run("captions without progressToken", func(t *testing.T) {
		events, ok := callTool(t, newSSEServer(), "captions", map[string]any{"source": wavPath}, "")
		if !ok {
			t.Fatal("missing tool result in SSE stream")
		}
		if len(events) != 0 {
			t.Fatalf("expected 0 notifications/progress events, got %#v", events)
		}
	})

	t.Run("clip", func(t *testing.T) {
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			t.Skip("ffmpeg not installed")
		}
		clipSrc := filepath.Join(t.TempDir(), "clip-src.wav")
		cmd := exec.Command("ffmpeg", "-hide_banner", "-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=3", clipSrc)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg: %v (%s)", err, out)
		}

		t.Run("with progressToken", func(t *testing.T) {
			events, ok := callTool(t, newSSEServer(), "clip", map[string]any{
				"source":          clipSrc,
				"query":           "Hello there",
				"snap_to_silence": false,
			}, "tok-clip")
			if !ok {
				t.Fatal("missing tool result in SSE stream")
			}
			if len(events) == 0 {
				t.Fatal("expected notifications/progress events, got 0")
			}
			for _, ev := range events {
				if ev.ProgressToken != "tok-clip" {
					t.Fatalf("progressToken=%v want tok-clip", ev.ProgressToken)
				}
			}
		})

		t.Run("without progressToken", func(t *testing.T) {
			events, ok := callTool(t, newSSEServer(), "clip", map[string]any{
				"source":          clipSrc,
				"query":           "Hello there",
				"snap_to_silence": false,
			}, "")
			if !ok {
				t.Fatal("missing tool result in SSE stream")
			}
			if len(events) != 0 {
				t.Fatalf("expected 0 notifications/progress events, got %#v", events)
			}
		})
	})
}

func TestLogToolCallSuccessAndError(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := &Server{cfg: config.Config{}, log: log}
	s.logToolCall("transcribe", time.Now(), &mcp.CallToolResult{}, nil)
	if !strings.Contains(buf.String(), `"msg":"mcp tool call"`) || !strings.Contains(buf.String(), `"tool":"transcribe"`) || !strings.Contains(buf.String(), `"duration_ms"`) || !strings.Contains(buf.String(), `"is_error":false`) {
		t.Fatalf("success record missing: %s", buf.String())
	}
	buf.Reset()
	s.logToolCall("lookup", time.Now(), &mcp.CallToolResult{IsError: true}, nil)
	if !strings.Contains(buf.String(), `"is_error":true`) || !strings.Contains(buf.String(), `"tool":"lookup"`) {
		t.Fatalf("error record missing: %s", buf.String())
	}
}

func TestOriginRejectionLogging(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := withOriginRejectionLogging(withOriginProtection(next, nil, log), log)
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Host = "127.0.0.1:8084"
	req.Header.Set("Origin", "https://evil.example")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("status=%d", rr.Code)
	}
	if !strings.Contains(buf.String(), `"msg":"origin rejected"`) || !strings.Contains(buf.String(), `"level":"WARN"`) {
		t.Fatalf("expected origin rejected warn, got %s", buf.String())
	}
	if strings.Contains(buf.String(), "evil.example") || strings.Contains(buf.String(), "127.0.0.1") {
		t.Fatalf("log leaked Origin/Host: %s", buf.String())
	}
	// Allowed request must not log a rejection.
	buf.Reset()
	req2 := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	h.ServeHTTP(httptest.NewRecorder(), req2)
	if strings.Contains(buf.String(), "origin rejected") {
		t.Fatalf("unexpected rejection log: %s", buf.String())
	}
}
