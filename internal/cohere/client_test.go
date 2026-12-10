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
