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

func TestResolvePathJailSymlinksAndPrefix(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "audio")
	outsideDir := filepath.Join(base, "outside")
	siblingDir := filepath.Join(base, "audio-other")
	for _, dir := range []string{root, outsideDir, siblingDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	insideFile := filepath.Join(root, "inside.mp3")
	if err := os.WriteFile(insideFile, []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideDir, "secret.mp3")
	if err := os.WriteFile(outsideFile, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	siblingFile := filepath.Join(siblingDir, "ep.mp3")
	if err := os.WriteFile(siblingFile, []byte("sibling"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Symlink inside root targeting an existing file outside root -> ErrPathDenied.
	escapeFileLink := filepath.Join(root, "escape.mp3")
	if err := os.Symlink(outsideFile, escapeFileLink); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve(context.Background(), escapeFileLink, Options{AudioRoot: root, MaxFileSizeMB: 1}); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("symlink file escape: expected ErrPathDenied, got %v", err)
	}

	// 2. Symlinked directory inside root targeting an outside directory -> ErrPathDenied (existing and missing).
	escapeDirLink := filepath.Join(root, "escape-dir")
	if err := os.Symlink(outsideDir, escapeDirLink); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve(context.Background(), filepath.Join(escapeDirLink, "secret.mp3"), Options{AudioRoot: root, MaxFileSizeMB: 1}); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("symlink dir existing file escape: expected ErrPathDenied, got %v", err)
	}
	if _, err := Resolve(context.Background(), filepath.Join(escapeDirLink, "missing.mp3"), Options{AudioRoot: root, MaxFileSizeMB: 1}); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("symlink dir missing file escape: expected ErrPathDenied, got %v", err)
	}

	// 3. Dangling symlinks inside root targeting outside root (absolute and relative) -> ErrPathDenied.
	danglingAbs := filepath.Join(root, "dangling-abs.mp3")
	if err := os.Symlink(filepath.Join(outsideDir, "missing.mp3"), danglingAbs); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve(context.Background(), danglingAbs, Options{AudioRoot: root, MaxFileSizeMB: 1}); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("dangling abs symlink escape: expected ErrPathDenied, got %v", err)
	}
	danglingRel := filepath.Join(root, "dangling-rel.mp3")
	if err := os.Symlink(filepath.Join("..", "outside", "missing.mp3"), danglingRel); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve(context.Background(), danglingRel, Options{AudioRoot: root, MaxFileSizeMB: 1}); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("dangling rel symlink escape: expected ErrPathDenied, got %v", err)
	}

	// 4. Dangling symlink inside root targeting a missing file inside root -> ErrSourceNotFound.
	danglingInside := filepath.Join(root, "dangling-inside.mp3")
	if err := os.Symlink(filepath.Join(root, "not-here.mp3"), danglingInside); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve(context.Background(), danglingInside, Options{AudioRoot: root, MaxFileSizeMB: 1}); !errors.Is(err, ErrSourceNotFound) {
		t.Fatalf("dangling inside symlink: expected ErrSourceNotFound, got %v", err)
	}

	// 5. Symlink inside root targeting an existing file inside root -> succeeds with canonical path.
	insideLink := filepath.Join(root, "inside-link.mp3")
	if err := os.Symlink(insideFile, insideLink); err != nil {
		t.Fatal(err)
	}
	got, err := Resolve(context.Background(), insideLink, Options{AudioRoot: root, MaxFileSizeMB: 1})
	if err != nil {
		t.Fatalf("inside symlink: %v", err)
	}
	got.Cleanup()
	wantReal, err := filepath.EvalSymlinks(insideFile)
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != wantReal {
		t.Fatalf("inside symlink path = %q, want %q", got.Path, wantReal)
	}

	// 6. Legitimate filenames and directories starting with ".." inside root -> succeed.
	dotDotFile := filepath.Join(root, "..episode.mp3")
	if err := os.WriteFile(dotDotFile, []byte("dotdot"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = Resolve(context.Background(), dotDotFile, Options{AudioRoot: root, MaxFileSizeMB: 1})
	if err != nil {
		t.Fatalf("..episode.mp3: %v", err)
	}
	got.Cleanup()

	dotDotDir := filepath.Join(root, "..notes")
	if err := os.MkdirAll(dotDotDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dotDotSubFile := filepath.Join(dotDotDir, "ep.mp3")
	if err := os.WriteFile(dotDotSubFile, []byte("dotdotsub"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = Resolve(context.Background(), dotDotSubFile, Options{AudioRoot: root, MaxFileSizeMB: 1})
	if err != nil {
		t.Fatalf("..notes/ep.mp3: %v", err)
	}
	got.Cleanup()

	// 7. Sibling directory sharing a prefix with root -> ErrPathDenied.
	if _, err := Resolve(context.Background(), siblingFile, Options{AudioRoot: root, MaxFileSizeMB: 1}); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("sibling prefix escape: expected ErrPathDenied, got %v", err)
	}

	// 8. MCP_AUDIO_ROOT itself accessed through a symlinked directory path.
	rootSymlink := filepath.Join(base, "audio-link")
	if err := os.Symlink(root, rootSymlink); err != nil {
		t.Fatal(err)
	}
	got, err = Resolve(context.Background(), filepath.Join(rootSymlink, "inside.mp3"), Options{AudioRoot: rootSymlink, MaxFileSizeMB: 1})
	if err != nil {
		t.Fatalf("symlinked AudioRoot valid file: %v", err)
	}
	got.Cleanup()
	if _, err := Resolve(context.Background(), filepath.Join(rootSymlink, "escape.mp3"), Options{AudioRoot: rootSymlink, MaxFileSizeMB: 1}); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("symlinked AudioRoot escape: expected ErrPathDenied, got %v", err)
	}
}
