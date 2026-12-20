package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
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
	if _, err := Resolve(context.Background(), missing, Options{AudioRoot: root, MaxFileSizeMB: 1}); !errors.Is(err, ErrSourceNotFound) {
		t.Fatalf("expected ErrSourceNotFound, got %v", err)
	} else if strings.Contains(err.Error(), missing) {
		t.Fatalf("error must not leak path, got %v", err)
	}
}

func TestDownloadUnavailableURLReturnsTypedError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	_, err := Resolve(context.Background(), srv.URL+"/gone.mp3", Options{MaxFileSizeMB: 1, AllowPrivateURLs: true})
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

	got, err := Resolve(context.Background(), redir.URL+"/start", Options{MaxFileSizeMB: 1, AllowPrivateURLs: true})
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

	_, err := Resolve(context.Background(), srv.URL+"/start", Options{MaxFileSizeMB: 1, AllowPrivateURLs: true})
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

func TestIsBlockedAddr(t *testing.T) {
	tests := []struct {
		ip      string
		blocked bool
	}{
		{"127.0.0.1", true},
		{"::1", true},
		{"10.0.0.1", true},
		{"172.16.0.1", true},
		{"192.168.1.1", true},
		{"fc00::1", true},
		{"169.254.169.254", true},
		{"fe80::1", true},
		{"0.0.0.0", true},
		{"::", true},
		{"224.0.0.1", true},
		{"ff02::1", true},
		{"100.64.0.1", true},
		{"::ffff:127.0.0.1", true},
		{"::ffff:169.254.169.254", true},
		{"93.184.216.34", false},
		{"1.1.1.1", false},
		{"2606:2800:220:1:248:1893:25c8:1946", false},
	}
	for _, tc := range tests {
		addr, err := netip.ParseAddr(tc.ip)
		if err != nil {
			t.Fatalf("ParseAddr(%q): %v", tc.ip, err)
		}
		if got := isBlockedAddr(addr); got != tc.blocked {
			t.Errorf("isBlockedAddr(%q) = %v, want %v", tc.ip, got, tc.blocked)
		}
	}
	if !isBlockedAddr(netip.Addr{}) {
		t.Error("expected invalid zero netip.Addr to be blocked")
	}
}

func TestDownloadBlocksSSRFTargets(t *testing.T) {
	targets := []string{
		"http://127.0.0.1:8080/audio.mp3",
		"http://[::1]:8080/audio.mp3",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/internal.mp3",
	}
	for _, target := range targets {
		_, err := Resolve(context.Background(), target, Options{MaxFileSizeMB: 1})
		if !errors.Is(err, ErrURLBlocked) {
			t.Errorf("Resolve(%q) = %v, want ErrURLBlocked", target, err)
		}
	}
}

func TestDownloadBlocksRedirectToPrivateIP(t *testing.T) {
	origLookup := lookupIPAddr
	origDial := dialContext
	t.Cleanup(func() {
		lookupIPAddr = origLookup
		dialContext = origDial
	})

	var targetRedirect string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetRedirect, http.StatusFound)
	}))
	defer srv.Close()

	lookupIPAddr = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host == "public.example.test" {
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		}
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	dialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == "93.184.216.34:80" {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}

	redirects := []string{
		srv.URL + "/secret.mp3",
		"http://169.254.169.254/latest/meta-data/",
		"file:///etc/passwd",
	}
	for _, redir := range redirects {
		targetRedirect = redir
		_, err := Resolve(context.Background(), "http://public.example.test/start.mp3", Options{MaxFileSizeMB: 1})
		if !errors.Is(err, ErrURLBlocked) {
			t.Errorf("redirect to %q: got %v, want ErrURLBlocked", redir, err)
		}
	}

	// DNS resolution returning a blocked IP alongside a public IP must also be rejected.
	lookupIPAddr = func(_ context.Context, _ string) ([]net.IPAddr, error) {
		return []net.IPAddr{
			{IP: net.ParseIP("93.184.216.34")},
			{IP: net.ParseIP("10.0.0.1")},
		}, nil
	}
	_, err := Resolve(context.Background(), "http://mixed.example.test/audio.mp3", Options{MaxFileSizeMB: 1})
	if !errors.Is(err, ErrURLBlocked) {
		t.Errorf("mixed DNS resolution: got %v, want ErrURLBlocked", err)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestDownloadPreservesInjectedTransport(t *testing.T) {
	called := false
	client := &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			called = true
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("custom-transport-audio")),
				Request:    r,
			}, nil
		}),
	}
	got, err := Resolve(context.Background(), "http://127.0.0.1:9999/audio.mp3", Options{
		MaxFileSizeMB: 1,
		HTTPClient:    client,
	})
	if err != nil {
		t.Fatalf("Resolve with custom transport: %v", err)
	}
	defer got.Cleanup()
	if !called {
		t.Fatal("expected injected HTTPClient.Transport to be called")
	}
	b, err := os.ReadFile(got.Path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "custom-transport-audio" {
		t.Fatalf("body=%q", b)
	}
}

func TestResolvePrivacyMarkerNotLoggedOrInError(t *testing.T) {
	const marker = "SECRET-MARKER"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(marker))
	}))
	defer srv.Close()
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	_, err := Resolve(context.Background(), srv.URL+"/SECRET-MARKER.mp3", Options{MaxFileSizeMB: 1, AllowPrivateURLs: true, Logger: log})
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), marker) {
		t.Fatalf("error leaked marker: %v", err)
	}
	if strings.Contains(buf.String(), marker) {
		t.Fatalf("logs leaked marker: %s", buf.String())
	}
	if !strings.Contains(buf.String(), `"msg":"source download"`) {
		t.Fatalf("expected source download warn, got %s", buf.String())
	}
	// Path kind with marker name must not leak either.
	root := t.TempDir()
	if _, err := Resolve(context.Background(), filepath.Join(root, "SECRET-MARKER.mp3"), Options{AudioRoot: root, MaxFileSizeMB: 1, Logger: log}); err == nil || strings.Contains(err.Error(), marker) {
		t.Fatalf("path error leaked marker or wrong: %v", err)
	}
}

func TestDownloadComputesStreamingSHA256(t *testing.T) {
	payload := []byte("example-audio-payload-for-streaming-hash")
	sum := sha256.Sum256(payload)
	want := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	got, err := Resolve(context.Background(), srv.URL+"/episode-42.mp3", Options{MaxFileSizeMB: 1, AllowPrivateURLs: true})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	defer got.Cleanup()
	if got.ContentHash != want {
		t.Fatalf("ContentHash=%q want=%q", got.ContentHash, want)
	}
}
