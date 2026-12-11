package source

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

	if _, err := Resolve(context.Background(), outside, Options{AudioRoot: root, MaxFileSizeMB: 1}); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("expected ErrPathDenied, got %v", err)
	}

	missing := filepath.Join(root, "does-not-exist.mp3")
	if _, err := Resolve(context.Background(), missing, Options{AudioRoot: root, MaxFileSizeMB: 1}); !errors.Is(err, ErrSourceNotFound) || !strings.Contains(err.Error(), missing) {
		t.Fatalf("expected ErrSourceNotFound naming path, got %v", err)
	}
}

func TestDownloadUnavailableURLReturnsTypedError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	_, err := Resolve(context.Background(), srv.URL+"/gone.mp3", Options{MaxFileSizeMB: 1})
	if !errors.Is(err, ErrSourceUnavailable) || !strings.Contains(err.Error(), "status=404") {
		t.Fatalf("expected ErrSourceUnavailable with status=404, got %v", err)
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
