package summarizer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestChatDisablesThinking(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Fatalf("path=%s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatal(err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": "Short summary."}},
			},
		})
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Model: "local-model", HTTPClient: srv.Client()}
	out, err := c.FullSummary(context.Background(), "local-model", "Episode 42 transcript.")
	if err != nil {
		t.Fatal(err)
	}
	if out != "Short summary." {
		t.Fatalf("out=%q", out)
	}
	kwargs, ok := gotBody["chat_template_kwargs"].(map[string]any)
	if !ok || kwargs["enable_thinking"] != false {
		t.Fatalf("expected enable_thinking=false, got %#v", gotBody["chat_template_kwargs"])
	}
	// enable_thinking is ignored by some reasoning models; low reasoning
	// effort is what actually caps reasoning before content is emitted.
	if gotBody["reasoning_effort"] != "low" {
		t.Fatalf("expected reasoning_effort=low, got %#v", gotBody["reasoning_effort"])
	}
}

func TestChatRetriesWithDoubledBudgetOnLengthTruncation(t *testing.T) {
	var budgets []float64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		budget, _ := body["max_tokens"].(float64)
		budgets = append(budgets, budget)
		if budget < 8192 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{"finish_reason": "length", "message": map[string]any{"content": ""}},
				},
				"usage": map[string]any{"completion_tokens": int(budget)},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"finish_reason": "stop", "message": map[string]any{"content": "Recovered summary."}},
			},
		})
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Model: "local-model", HTTPClient: srv.Client()}
	out, err := c.FullSummary(context.Background(), "local-model", "Episode 42 transcript.")
	if err != nil {
		t.Fatal(err)
	}
	if out != "Recovered summary." {
		t.Fatalf("out=%q", out)
	}
	if len(budgets) != 3 || budgets[0] != 2048 || budgets[1] != 4096 || budgets[2] != 8192 {
		t.Fatalf("budgets=%v, want [2048 4096 8192]", budgets)
	}
}

func TestChatEmptyContentWithoutLengthDoesNotRetry(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"finish_reason": "stop", "message": map[string]any{"content": ""}},
			},
		})
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Model: "local-model", HTTPClient: srv.Client()}
	_, err := c.FullSummary(context.Background(), "local-model", "Episode 42 transcript.")
	if err == nil || !strings.Contains(err.Error(), "empty response content") {
		t.Fatalf("err=%v, want empty response content", err)
	}
	if calls != 1 {
		t.Fatalf("calls=%d, want 1", calls)
	}
}

func TestResolveModelAutoDetectsFromModelsEndpoint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Fatalf("path=%s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"id": "example-local-model"}},
		})
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTPClient: srv.Client()}
	model, err := c.ResolveModel(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if model != "example-local-model" {
		t.Fatalf("model=%q", model)
	}
	// Explicit override wins without calling /v1/models.
	override, err := c.ResolveModel(context.Background(), "custom-model")
	if err != nil || override != "custom-model" {
		t.Fatalf("override=%q err=%v", override, err)
	}
}

func TestParseKeepSelections(t *testing.T) {
	fenced := "```json\n[{\"first\": 0, \"last\": 2, \"reason\": \"Main claim.\"}]\n```"
	sels, err := ParseKeepSelections(fenced)
	if err != nil {
		t.Fatal(err)
	}
	if len(sels) != 1 || !sels[0].HasIndices || sels[0].First != 0 || sels[0].Last != 2 {
		t.Fatalf("sels=%#v", sels)
	}

	wrapped := `{"keeps": [{"start": 10.5, "end": 22.0, "reason": "Key detail."}]}`
	sels2, err := ParseKeepSelections(wrapped)
	if err != nil {
		t.Fatal(err)
	}
	if len(sels2) != 1 || sels2[0].HasIndices || sels2[0].Start != 10.5 || sels2[0].End != 22.0 {
		t.Fatalf("sels2=%#v", sels2)
	}
}

func TestChatPrivacyMarkerNotLeaked(t *testing.T) {
	const marker = "SECRET-MARKER"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(marker))
	}))
	defer srv.Close()
	var buf bytes.Buffer
	c := &Client{BaseURL: srv.URL, Model: "local-model", HTTPClient: srv.Client(), Log: slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	_, err := c.Chat(context.Background(), "local-model", []Message{{Role: "user", Content: marker}}, 100)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), marker) || strings.Contains(buf.String(), marker) || strings.Contains(buf.String(), srv.URL) {
		t.Fatalf("marker/URL leaked: err=%v logs=%s", err, buf.String())
	}
	if !strings.Contains(buf.String(), `"status":500`) || !strings.Contains(buf.String(), `"body_bytes"`) {
		t.Fatalf("expected status/body_bytes in warn, got %s", buf.String())
	}
	// Unreachable must unwrap and stay sanitized.
	srv.Close()
	_, err = c.Chat(context.Background(), "local-model", []Message{{Role: "user", Content: "hi"}}, 100)
	if err == nil || strings.Contains(err.Error(), srv.URL) {
		t.Fatalf("unreachable error leaked URL: %v", err)
	}
	var ue *url.Error
	if !errors.As(err, &ue) {
		t.Fatalf("expected errors.As to *url.Error, got %T %v", err, err)
	}
}

func TestResolveModelPrivacyMarkerNotLeaked(t *testing.T) {
	const marker = "SECRET-MARKER"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(marker))
	}))
	defer srv.Close()
	var buf bytes.Buffer
	c := &Client{BaseURL: srv.URL, HTTPClient: srv.Client(), Log: slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	_, err := c.ResolveModel(context.Background(), "")
	if err == nil || strings.Contains(err.Error(), marker) || strings.Contains(buf.String(), marker) || strings.Contains(buf.String(), srv.URL) {
		t.Fatalf("marker/URL leaked: err=%v logs=%s", err, buf.String())
	}
}
