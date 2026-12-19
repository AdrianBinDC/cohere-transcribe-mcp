// Package config loads process settings from the environment.
package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config holds runtime settings for the MCP HTTP server and Cohere upstream.
type Config struct {
	Listen                 string
	BaseURL                string
	Model                  string
	AudioRoot              string
	MaxInFlight            int
	HTTPTimeout            time.Duration
	MaxDurationS           float64
	MaxFileSizeMB          int64
	AllowedOrigins         []string // extra Origins allowed on /mcp (same-origin always ok)
	CacheEnabled           bool
	CacheDB                string
	CacheTTLDays           int
	SummarizerBaseURL      string
	SummarizerModel        string
	SummarizerAPIKey       string
	DigestAudioDir         string
	DigestAudioTTLMinutes  int
	DigestAudioBitrateKbps int
	// JSONResponse forces application/json tool responses instead of SSE.
	// Default false so long tools can emit progress and cancel on disconnect.
	JSONResponse     bool
	AllowPrivateURLs bool
	LogLevel         slog.Level
	LogFormat        string
}

// Load reads configuration from environment variables with safe defaults.
func Load() (Config, error) {
	cfg := Config{
		Listen:                getenv("MCP_LISTEN", "127.0.0.1:8084"),
		BaseURL:               strings.TrimRight(getenv("COHERE_BASE_URL", "http://127.0.0.1:8011"), "/"),
		Model:                 getenv("COHERE_MODEL", "cohere-nano"),
		AudioRoot:             getenv("MCP_AUDIO_ROOT", ""),
		MaxInFlight:           getenvInt("MCP_MAX_IN_FLIGHT", 8),
		HTTPTimeout:           time.Duration(getenvInt("MCP_HTTP_TIMEOUT_S", 600)) * time.Second,
		MaxDurationS:          getenvFloat("MCP_MAX_DURATION_S", 3900),
		MaxFileSizeMB:         int64(getenvInt("MCP_MAX_FILE_SIZE_MB", 700)),
		AllowedOrigins:        nil,
		CacheEnabled:          getenvBool("MCP_CACHE", true),
		CacheDB:               getenv("MCP_CACHE_DB", ""),
		CacheTTLDays:          getenvInt("MCP_CACHE_TTL_DAYS", 30),
		SummarizerBaseURL:     strings.TrimRight(getenv("MCP_SUMMARIZER_BASE_URL", "http://127.0.0.1:8000"), "/"),
		SummarizerModel:       strings.TrimSpace(getenv("MCP_SUMMARIZER_MODEL", "")),
		SummarizerAPIKey:      strings.TrimSpace(getenv("MCP_SUMMARIZER_API_KEY", "")),
		DigestAudioDir:        strings.TrimSpace(getenv("MCP_DIGEST_AUDIO_DIR", "")),
		DigestAudioTTLMinutes: getenvInt("MCP_DIGEST_AUDIO_TTL_MINUTES", 30),
		JSONResponse:          getenvBool("MCP_JSON_RESPONSE", false),
		AllowPrivateURLs:      getenvBool("MCP_ALLOW_PRIVATE_URLS", false),
	}
	origins, err := parseAllowedOrigins(os.Getenv("MCP_ALLOWED_ORIGINS"))
	if err != nil {
		return Config{}, err
	}
	cfg.AllowedOrigins = origins
	bitrateKbps, err := parseAudioBitrateKbps(os.Getenv("MCP_AUDIO_BITRATE"), 48)
	if err != nil {
		return Config{}, err
	}
	cfg.DigestAudioBitrateKbps = bitrateKbps
	logLevel, err := parseLogLevel(os.Getenv("MCP_LOG_LEVEL"))
	if err != nil {
		return Config{}, err
	}
	cfg.LogLevel = logLevel
	logFormat, err := parseLogFormat(os.Getenv("MCP_LOG_FORMAT"))
	if err != nil {
		return Config{}, err
	}
	cfg.LogFormat = logFormat
	if cfg.CacheDB == "" {
		cfg.CacheDB = defaultCacheDB()
	}
	if cfg.DigestAudioDir == "" {
		cfg.DigestAudioDir = defaultDigestAudioDir()
	}
	if cfg.CacheTTLDays < 0 {
		return Config{}, fmt.Errorf("MCP_CACHE_TTL_DAYS must be >= 0")
	}
	if cfg.DigestAudioTTLMinutes < 1 {
		return Config{}, fmt.Errorf("MCP_DIGEST_AUDIO_TTL_MINUTES must be >= 1")
	}
	if cfg.MaxInFlight < 1 {
		return Config{}, fmt.Errorf("MCP_MAX_IN_FLIGHT must be >= 1")
	}
	if cfg.Listen == "" {
		return Config{}, fmt.Errorf("MCP_LISTEN must not be empty")
	}
	if cfg.BaseURL == "" {
		return Config{}, fmt.Errorf("COHERE_BASE_URL must not be empty")
	}
	return cfg, nil
}

func parseLogLevel(raw string) (slog.Level, error) {
	switch strings.TrimSpace(strings.ToLower(raw)) {
	case "":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("MCP_LOG_LEVEL: invalid value %q (want debug|info|warn|error)", raw)
	}
}

func parseLogFormat(raw string) (string, error) {
	switch strings.TrimSpace(strings.ToLower(raw)) {
	case "":
		return "json", nil
	case "json":
		return "json", nil
	case "text":
		return "text", nil
	default:
		return "", fmt.Errorf("MCP_LOG_FORMAT: invalid value %q (want json|text)", raw)
	}
}

func parseAudioBitrateKbps(raw string, def int) (int, error) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return def, nil
	}
	s = strings.TrimSuffix(s, "kbps")
	s = strings.TrimSuffix(s, "k")
	s = strings.TrimSpace(s)
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("MCP_AUDIO_BITRATE: invalid value %q", raw)
	}
	if v < 16 || v > 320 {
		return 0, fmt.Errorf("MCP_AUDIO_BITRATE: %dk out of range (want 16..320)", v)
	}
	return v, nil
}

// parseAllowedOrigins splits a comma-separated Origin allowlist.
// Empty input yields nil. Each entry must be an absolute http(s) origin
// (scheme + host[+port], no path), e.g. https://app.example.com.
func parseAllowedOrigins(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		origin := strings.TrimSpace(p)
		if origin == "" {
			continue
		}
		if err := validateOrigin(origin); err != nil {
			return nil, fmt.Errorf("MCP_ALLOWED_ORIGINS: %w", err)
		}
		out = append(out, origin)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func validateOrigin(origin string) error {
	u, err := url.Parse(origin)
	if err != nil {
		return fmt.Errorf("invalid origin %q: %w", origin, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("origin %q must use http or https", origin)
	}
	if u.Host == "" {
		return fmt.Errorf("origin %q must include a host", origin)
	}
	if u.Path != "" && u.Path != "/" {
		return fmt.Errorf("origin %q must not include a path", origin)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fmt.Errorf("origin %q must not include userinfo, query, or fragment", origin)
	}
	// Normalize trailing slash away so AddTrustedOrigin keys match browser Origins.
	if strings.HasSuffix(origin, "/") {
		return fmt.Errorf("origin %q must not end with /", origin)
	}
	return nil
}

// CacheTTL returns the cache entry lifetime. Zero means no expiry.
func (c Config) CacheTTL() time.Duration {
	if c.CacheTTLDays <= 0 {
		return 0
	}
	return time.Duration(c.CacheTTLDays) * 24 * time.Hour
}

// DigestAudioTTL returns the short-lived digest MP3 lifetime.
func (c Config) DigestAudioTTL() time.Duration {
	if c.DigestAudioTTLMinutes <= 0 {
		return 30 * time.Minute
	}
	return time.Duration(c.DigestAudioTTLMinutes) * time.Minute
}

func defaultDigestAudioDir() string {
	return filepath.Join(os.TempDir(), "cohere-transcribe-mcp-digest")
}

func defaultCacheDB() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "cache.db"
	}
	return filepath.Join(home, ".local", "share", "cohere-transcribe-mcp", "cache.db")
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getenvInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

func getenvFloat(key string, fallback float64) float64 {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return fallback
	}
	return n
}

func getenvBool(key string, fallback bool) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	if v == "" {
		return fallback
	}
	switch v {
	case "0", "false", "off", "no":
		return false
	case "1", "true", "on", "yes":
		return true
	default:
		return fallback
	}
}
