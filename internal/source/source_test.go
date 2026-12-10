package source

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestResolvePathJail(t *testing.T) {
	root := t.TempDir()
	okFile := filepath.Join(root, "a.mp3")
	if err := os.WriteFile(okFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "b.mp3")
	if err := os.WriteFile(outside, []byte("y"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := Resolve(context.Background(), okFile, Options{AudioRoot: root, MaxFileSizeMB: 1})
	if err != nil {
		t.Fatalf("ok path: %v", err)
	}
	got.Cleanup()

	if _, err := Resolve(context.Background(), outside, Options{AudioRoot: root, MaxFileSizeMB: 1}); err == nil {
		t.Fatal("expected jail escape error")
	}
}

func TestDownloadFollowsRedirects(t *testing.T) {
	final := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("audio-bytes"))
	}))
	defer final.Close()

	hops := 0
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hops++
		http.Redirect(w, r, final.URL+"/ep.mp3", http.StatusFound)
	}))
	defer redir.Close()

	got, err := Resolve(context.Background(), redir.URL+"/start", Options{MaxFileSizeMB: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer got.Cleanup()
	if hops != 1 {
		t.Fatalf("hops=%d", hops)
	}
	if got.SourceKind != "url" {
		t.Fatalf("kind=%s", got.SourceKind)
	}
	b, err := os.ReadFile(got.Path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "audio-bytes" {
		t.Fatalf("body=%q", b)
	}
}

func TestDownloadRedirectLimit(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/next", http.StatusFound)
	}))
	defer srv.Close()

	_, err := Resolve(context.Background(), srv.URL+"/start", Options{MaxFileSizeMB: 1})
	if err == nil {
		t.Fatal("expected redirect limit error")
	}
}
