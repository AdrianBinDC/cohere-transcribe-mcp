// Package config loads process settings from the environment.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config holds runtime settings for the MCP HTTP server and Cohere upstream.
type Config struct {
	Listen                string
	BaseURL               string
	Model                 string
	AudioRoot             string
	MaxInFlight           int
	HTTPTimeout           time.Duration
	MaxDurationS          float64
	MaxFileSizeMB         int64
	CacheEnabled          bool
	CacheDB               string
	CacheTTLDays          int
	SummarizerBaseURL     string
	SummarizerModel       string
	SummarizerAPIKey      string
	DigestAudioDir        string
	DigestAudioTTLMinutes int
}

// Load reads configuration from environment variables with safe defaults.
func Load() (Config, error) {
	cfg := Config{
		Listen:                getenv("MCP_LISTEN", ":8084"),
		BaseURL:               strings.TrimRight(getenv("COHERE_BASE_URL", "http://127.0.0.1:8011"), "/"),
		Model:                 getenv("COHERE_MODEL", "cohere-nano"),
		AudioRoot:             getenv("MCP_AUDIO_ROOT", ""),
		MaxInFlight:           getenvInt("MCP_MAX_IN_FLIGHT", 8),
		HTTPTimeout:           time.Duration(getenvInt("MCP_HTTP_TIMEOUT_S", 600)) * time.Second,
		MaxDurationS:          getenvFloat("MCP_MAX_DURATION_S", 3900),
		MaxFileSizeMB:         int64(getenvInt("MCP_MAX_FILE_SIZE_MB", 700)),
		CacheEnabled:          getenvBool("MCP_CACHE", true),
		CacheDB:               getenv("MCP_CACHE_DB", ""),
		CacheTTLDays:          getenvInt("MCP_CACHE_TTL_DAYS", 30),
		SummarizerBaseURL:     strings.TrimRight(getenv("MCP_SUMMARIZER_BASE_URL", "http://127.0.0.1:8000"), "/"),
		SummarizerModel:       strings.TrimSpace(getenv("MCP_SUMMARIZER_MODEL", "")),
		SummarizerAPIKey:      strings.TrimSpace(getenv("MCP_SUMMARIZER_API_KEY", "")),
		DigestAudioDir:        strings.TrimSpace(getenv("MCP_DIGEST_AUDIO_DIR", "")),
		DigestAudioTTLMinutes: getenvInt("MCP_DIGEST_AUDIO_TTL_MINUTES", 30),
	}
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
