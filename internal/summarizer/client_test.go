package summarizer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
