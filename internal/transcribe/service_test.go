package transcribe

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/config"
)

func TestRunHappyPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "hi there", "duration": 2.0, "language": "en"})
	}))
	defer srv.Close()

	f := filepath.Join(t.TempDir(), "a.wav")
	if err := os.WriteFile(f, []byte("RIFF...."), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		BaseURL:       srv.URL,
		Model:         "cohere-nano",
		MaxInFlight:   2,
		HTTPTimeout:   0, // client default path still works via Timeout 0 = no timeout
		MaxDurationS:  3900,
		MaxFileSizeMB: 700,
	}
	// Force HTTP client via service construction — Timeout 0 is ok for tests.
	svc := New(cfg, slog.Default())
	svc.client.HTTPClient = srv.Client()

	// Skip ffprobe failure by... if ffprobe missing, service continues. Fine.

	out, err := svc.Run(context.Background(), Request{Source: f})
	if err != nil {
		t.Fatal(err)
	}
	if out.Text != "hi there" || out.Model != "cohere-nano" {
		t.Fatalf("%+v", out)
	}
}
