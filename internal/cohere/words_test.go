package cohere

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestTranscribeWordsRequestsTimestamps(t *testing.T) {
	var sawFormat, sawWords bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		sawFormat = r.FormValue("response_format") == "verbose_json"
		sawWords = false
		for _, v := range r.MultipartForm.Value["timestamp_granularities[]"] {
			if v == "word" {
				sawWords = true
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"text": "Hello there.",
			"words": []map[string]any{
				{"word": "Hello", "start": 0.32, "end": 0.6},
				{"word": "there.", "start": 0.62, "end": 1.2},
			},
		})
	}))
	defer srv.Close()

	f := filepath.Join(t.TempDir(), "a.wav")
	if err := os.WriteFile(f, []byte("RIFF"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Client{BaseURL: srv.URL, HTTPClient: srv.Client()}
	words, err := c.TranscribeWords(context.Background(), TranscribeRequest{FilePath: f, Model: "cohere-nano"})
	if err != nil {
		t.Fatal(err)
	}
	if !sawFormat || !sawWords {
		t.Fatalf("format=%v words=%v", sawFormat, sawWords)
	}
	if len(words) != 2 || words[0].Word != "Hello" || words[1].End != 1.2 {
		t.Fatalf("words=%#v", words)
	}
}
