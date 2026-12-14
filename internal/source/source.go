// Package source resolves a local path or audio URL into a temp/local file.
package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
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
	ErrURLBlocked        = errors.New("source URL target address is blocked")
)

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

var lookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
	return net.DefaultResolver.LookupIPAddr(ctx, host)
}

var dialContext = (&net.Dialer{
	Timeout:   30 * time.Second,
	KeepAlive: 30 * time.Second,
}).DialContext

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
	AudioRoot        string
	MaxFileSizeMB    int64
	HTTPClient       *http.Client
	AllowPrivateURLs bool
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
	target := abs
	if opt.AudioRoot != "" {
		confined, err := confinePath(opt.AudioRoot, abs)
		if err != nil {
			return nil, err
		}
		target = confined
	}
	st, err := os.Stat(target)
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
		Path:       target,
		Cleanup:    func() {},
		SourceKind: "path",
		Bytes:      st.Size(),
	}, nil
}

func confinePath(audioRoot, abs string) (string, error) {
	rootAbs, err := filepath.Abs(audioRoot)
	if err != nil {
		return "", fmt.Errorf("path: AUDIO_ROOT: %w", err)
	}
	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return "", fmt.Errorf("path: AUDIO_ROOT: %w", err)
	}
	// Reject lexically outside paths before touching the target on disk so
	// missing files outside MCP_AUDIO_ROOT never leak existence via ErrSourceNotFound.
	if !isWithinRoot(rootAbs, abs) && !isWithinRoot(rootReal, abs) {
		return "", fmt.Errorf("%w: %s", ErrPathDenied, abs)
	}
	realPath, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if escapedViaSymlink(rootReal, abs) {
				return "", fmt.Errorf("%w: %s", ErrPathDenied, abs)
			}
			return "", fmt.Errorf("%w: %s", ErrSourceNotFound, abs)
		}
		return "", fmt.Errorf("path: %s: %w", abs, err)
	}
	if !isWithinRoot(rootReal, realPath) {
		return "", fmt.Errorf("%w: %s", ErrPathDenied, abs)
	}
	return realPath, nil
}

func isWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func escapedViaSymlink(rootReal, abs string) bool {
	cur := abs
	for range 40 {
		if ancReal, ok := deepestExistingReal(cur); ok && !isWithinRoot(rootReal, ancReal) {
			return true
		}
		info, err := os.Lstat(cur)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			return false
		}
		target, err := os.Readlink(cur)
		if err != nil {
			return true
		}
		if !filepath.IsAbs(target) {
			dirReal, derr := filepath.EvalSymlinks(filepath.Dir(cur))
			if derr != nil {
				return true
			}
			target = filepath.Join(dirReal, target)
		}
		cur = filepath.Clean(target)
		if !isWithinRoot(rootReal, cur) {
			return true
		}
	}
	return true
}

func deepestExistingReal(p string) (string, bool) {
	cur := filepath.Dir(p)
	for {
		if realPath, err := filepath.EvalSymlinks(cur); err == nil {
			return realPath, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		cur = parent
	}
}

func isBlockedAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() {
		return true
	}
	return addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		cgnatPrefix.Contains(addr)
}

func safeTransport() *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// Disable ambient proxy env vars so HTTP_PROXY/HTTPS_PROXY cannot bypass IP checks.
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		if addr, err := netip.ParseAddr(host); err == nil {
			if isBlockedAddr(addr) {
				return nil, fmt.Errorf("%w: %s", ErrURLBlocked, addr)
			}
			return dialContext(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
		}
		ips, err := lookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("lookup %s: no addresses", host)
		}
		valid := make([]netip.Addr, 0, len(ips))
		for _, ip := range ips {
			addr, ok := netip.AddrFromSlice(ip.IP)
			if !ok || isBlockedAddr(addr) {
				return nil, fmt.Errorf("%w: %s resolved to %s", ErrURLBlocked, host, addr)
			}
			valid = append(valid, addr.Unmap())
		}
		var lastErr error
		for _, addr := range valid {
			conn, err := dialContext(ctx, network, net.JoinHostPort(addr.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
	return tr
}

func downloadURL(ctx context.Context, raw string, opt Options) (*Resolved, error) {
	timeout := 10 * time.Minute
	if opt.HTTPClient != nil && opt.HTTPClient.Timeout > 0 {
		timeout = opt.HTTPClient.Timeout
	}
	var transport http.RoundTripper
	switch {
	case opt.HTTPClient != nil && opt.HTTPClient.Transport != nil:
		transport = opt.HTTPClient.Transport
	case !opt.AllowPrivateURLs:
		tr := safeTransport()
		defer tr.CloseIdleConnections()
		transport = tr
	}
	// Manual redirect following so we can cap hops, enforce http/https, and keep the final host.
	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("download: redirect limit exceeded after %d hops", maxRedirects)
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("%w: unsupported redirect scheme %q", ErrURLBlocked, req.URL.Scheme)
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
		if errors.Is(err, ErrURLBlocked) {
			return nil, fmt.Errorf("%w (host=%s)", err, host)
		}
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
