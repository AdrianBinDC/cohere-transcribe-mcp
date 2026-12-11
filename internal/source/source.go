// Package source resolves a local path or audio URL into a temp/local file.
package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const maxRedirects = 10

// Sentinel errors classify audio resolution failures for callers and logs.
var (
	ErrSourceNotFound    = errors.New("local audio file not found")
	ErrPathDenied        = errors.New("local audio path outside MCP_AUDIO_ROOT")
	ErrSourceUnavailable = errors.New("source URL could not be retrieved")
)

// Resolved is a local file ready for upload (may be a temp file).
type Resolved struct {
	Path       string
	Cleanup    func()
	SourceKind string // path|url
	Host       string
	Bytes      int64
}

// Options control download and path confinement.
type Options struct {
	AudioRoot     string
	MaxFileSizeMB int64
	HTTPClient    *http.Client
}

// Resolve turns source into a local file. Caller must run Cleanup when done.
func Resolve(ctx context.Context, source string, opt Options) (*Resolved, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, fmt.Errorf("resolve: source is empty")
	}
	if isURL(source) {
		return downloadURL(ctx, source, opt)
	}
	return resolvePath(source, opt)
}

func isURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

func resolvePath(source string, opt Options) (*Resolved, error) {
	abs, err := filepath.Abs(source)
	if err != nil {
		return nil, fmt.Errorf("path: %w", err)
	}
	if opt.AudioRoot != "" {
		root, err := filepath.Abs(opt.AudioRoot)
		if err != nil {
			return nil, fmt.Errorf("path: AUDIO_ROOT: %w", err)
		}
		rel, err := filepath.Rel(root, abs)
		if err != nil || strings.HasPrefix(rel, "..") {
			return nil, fmt.Errorf("%w: %s", ErrPathDenied, abs)
		}
	}
	st, err := os.Stat(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrSourceNotFound, abs)
		}
		return nil, fmt.Errorf("path: %s: %w", abs, err)
	}
	if st.IsDir() {
		return nil, fmt.Errorf("path: %s is a directory", abs)
	}
	maxBytes := opt.MaxFileSizeMB * 1024 * 1024
	if maxBytes > 0 && st.Size() > maxBytes {
		return nil, fmt.Errorf("path: file is %d bytes; max is %d MB", st.Size(), opt.MaxFileSizeMB)
	}
	return &Resolved{
		Path:       abs,
		Cleanup:    func() {},
		SourceKind: "path",
		Bytes:      st.Size(),
	}, nil
}

func downloadURL(ctx context.Context, raw string, opt Options) (*Resolved, error) {
	client := opt.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	// Manual redirect following so we can cap hops and keep the final host.
	client = &http.Client{
		Timeout: client.Timeout,
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("download: redirect limit exceeded after %d hops", maxRedirects)
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, fmt.Errorf("download: %w", err)
	}
	req.Header.Set("User-Agent", "cohere-transcribe-mcp/1.0")

	resp, err := client.Do(req)
	if err != nil {
		host := hostOf(raw)
		return nil, fmt.Errorf("%w (host=%s): %w", ErrSourceUnavailable, host, err)
	}
	defer func() { _ = resp.Body.Close() }()

	finalHost := resp.Request.URL.Host
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w (host=%s status=%d)", ErrSourceUnavailable, finalHost, resp.StatusCode)
	}

	maxBytes := opt.MaxFileSizeMB * 1024 * 1024
	if maxBytes > 0 && resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("download: host=%s content-length %d exceeds %d MB", finalHost, resp.ContentLength, opt.MaxFileSizeMB)
	}

	tmp, err := os.CreateTemp("", "ctm-audio-*")
	if err != nil {
		return nil, fmt.Errorf("download: temp file: %w", err)
	}
	path := tmp.Name()
	cleanup := func() { _ = os.Remove(path) }

	var written int64
	reader := io.Reader(resp.Body)
	if maxBytes > 0 {
		reader = io.LimitReader(resp.Body, maxBytes+1)
	}
	written, err = io.Copy(tmp, reader)
	closeErr := tmp.Close()
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("download: host=%s: %w", finalHost, err)
	}
	if closeErr != nil {
		cleanup()
		return nil, fmt.Errorf("download: host=%s close: %w", finalHost, closeErr)
	}
	if maxBytes > 0 && written > maxBytes {
		cleanup()
		return nil, fmt.Errorf("download: host=%s exceeded %d MB", finalHost, opt.MaxFileSizeMB)
	}

	return &Resolved{
		Path:       path,
		Cleanup:    cleanup,
		SourceKind: "url",
		Host:       finalHost,
		Bytes:      written,
	}, nil
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}
