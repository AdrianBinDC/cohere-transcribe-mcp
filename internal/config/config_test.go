package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestLoadDefaults(t *testing.T) {
	t.Setenv("MCP_LISTEN", "")
	t.Setenv("COHERE_BASE_URL", "http://127.0.0.1:8011")
	t.Setenv("COHERE_MODEL", "cohere-nano")
	t.Setenv("MCP_MAX_IN_FLIGHT", "8")
	t.Setenv("MCP_HTTP_TIMEOUT_S", "600")
	t.Setenv("MCP_MAX_DURATION_S", "3900")
	t.Setenv("MCP_MAX_FILE_SIZE_MB", "700")
	t.Setenv("MCP_CACHE", "")
	t.Setenv("MCP_CACHE_DB", "")
	t.Setenv("MCP_CACHE_TTL_DAYS", "")
	t.Setenv("MCP_SUMMARIZER_BASE_URL", "")
	t.Setenv("MCP_SUMMARIZER_MODEL", "")
	t.Setenv("MCP_SUMMARIZER_API_KEY", "")
	t.Setenv("MCP_DIGEST_AUDIO_DIR", "")
	t.Setenv("MCP_DIGEST_AUDIO_TTL_MINUTES", "")
	t.Setenv("MCP_AUDIO_BITRATE", "")
	t.Setenv("MCP_ALLOWED_ORIGINS", "")
	t.Setenv("MCP_JSON_RESPONSE", "")
	t.Setenv("MCP_ALLOW_PRIVATE_URLS", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.JSONResponse {
		t.Fatal("JSONResponse should default false (SSE enabled)")
	}
	if cfg.AllowPrivateURLs {
		t.Fatal("AllowPrivateURLs should default false")
	}
	if len(cfg.AllowedOrigins) != 0 {
		t.Fatalf("AllowedOrigins=%v", cfg.AllowedOrigins)
	}
	if cfg.Listen != "127.0.0.1:8084" {
		t.Fatalf("Listen=%q", cfg.Listen)
	}
	if cfg.BaseURL != "http://127.0.0.1:8011" {
		t.Fatalf("BaseURL=%q", cfg.BaseURL)
	}
	if cfg.Model != "cohere-nano" {
		t.Fatalf("Model=%q", cfg.Model)
	}
	if cfg.MaxInFlight != 8 {
		t.Fatalf("MaxInFlight=%d", cfg.MaxInFlight)
	}
	if cfg.HTTPTimeout != 600*time.Second {
		t.Fatalf("HTTPTimeout=%v", cfg.HTTPTimeout)
	}
	if !cfg.CacheEnabled {
		t.Fatal("CacheEnabled should default true")
	}
	if cfg.CacheTTLDays != 30 {
		t.Fatalf("CacheTTLDays=%d", cfg.CacheTTLDays)
	}
	if cfg.CacheDB == "" || !strings.HasSuffix(cfg.CacheDB, "cohere-transcribe-mcp/cache.db") {
		t.Fatalf("CacheDB=%q", cfg.CacheDB)
	}
	if cfg.SummarizerBaseURL != "http://127.0.0.1:8000" {
		t.Fatalf("SummarizerBaseURL=%q", cfg.SummarizerBaseURL)
	}
	if cfg.SummarizerModel != "" {
		t.Fatalf("SummarizerModel=%q", cfg.SummarizerModel)
	}
	if cfg.DigestAudioDir == "" || !strings.HasSuffix(cfg.DigestAudioDir, "cohere-transcribe-mcp-digest") {
		t.Fatalf("DigestAudioDir=%q", cfg.DigestAudioDir)
	}
	if cfg.DigestAudioTTL() != 30*time.Minute {
		t.Fatalf("DigestAudioTTL=%v", cfg.DigestAudioTTL())
	}
	if cfg.DigestAudioBitrateKbps != 48 {
		t.Fatalf("DigestAudioBitrateKbps=%d want 48", cfg.DigestAudioBitrateKbps)
	}
}

func TestLoadCacheDisabled(t *testing.T) {
	t.Setenv("MCP_LISTEN", ":8084")
	t.Setenv("COHERE_BASE_URL", "http://127.0.0.1:8011")
	t.Setenv("MCP_MAX_IN_FLIGHT", "8")
	t.Setenv("MCP_CACHE", "0")
	t.Setenv("MCP_CACHE_DB", "/data/cache.db")
	t.Setenv("MCP_CACHE_TTL_DAYS", "7")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CacheEnabled {
		t.Fatal("expected cache disabled")
	}
	if cfg.CacheDB != "/data/cache.db" {
		t.Fatalf("CacheDB=%q", cfg.CacheDB)
	}
	if cfg.CacheTTL() != 7*24*time.Hour {
		t.Fatalf("ttl=%v", cfg.CacheTTL())
	}
}

func TestLoadRejectsBadInFlight(t *testing.T) {
	t.Setenv("MCP_MAX_IN_FLIGHT", "0")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for MCP_MAX_IN_FLIGHT=0")
	}
}

func TestLoadRejectsBadDigestAudioTTL(t *testing.T) {
	t.Setenv("MCP_DIGEST_AUDIO_TTL_MINUTES", "0")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for MCP_DIGEST_AUDIO_TTL_MINUTES=0")
	}
}

func TestLoadAllowedOrigins(t *testing.T) {
	t.Setenv("MCP_LISTEN", ":8084")
	t.Setenv("COHERE_BASE_URL", "http://127.0.0.1:8011")
	t.Setenv("MCP_MAX_IN_FLIGHT", "8")
	t.Setenv("MCP_ALLOWED_ORIGINS", "https://app.example.com, http://127.0.0.1:3000")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := []string{"https://app.example.com", "http://127.0.0.1:3000"}
	if len(cfg.AllowedOrigins) != len(want) {
		t.Fatalf("AllowedOrigins=%v", cfg.AllowedOrigins)
	}
	for i := range want {
		if cfg.AllowedOrigins[i] != want[i] {
			t.Fatalf("AllowedOrigins[%d]=%q want %q", i, cfg.AllowedOrigins[i], want[i])
		}
	}
}

func TestLoadRejectsBadAllowedOrigins(t *testing.T) {
	t.Setenv("MCP_LISTEN", ":8084")
	t.Setenv("COHERE_BASE_URL", "http://127.0.0.1:8011")
	t.Setenv("MCP_MAX_IN_FLIGHT", "8")
	t.Setenv("MCP_ALLOWED_ORIGINS", "https://app.example.com/path")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for origin with path")
	}
}

func TestLoadAllowPrivateURLs(t *testing.T) {
	t.Setenv("MCP_ALLOW_PRIVATE_URLS", "1")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.AllowPrivateURLs {
		t.Fatal("expected AllowPrivateURLs=true when MCP_ALLOW_PRIVATE_URLS=1")
	}
}

func TestLoadAudioBitrate(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{"48k", 48},
		{"64", 64},
		{"96kbps", 96},
	}
	for _, tc := range cases {
		t.Setenv("MCP_AUDIO_BITRATE", tc.raw)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load(%q): %v", tc.raw, err)
		}
		if cfg.DigestAudioBitrateKbps != tc.want {
			t.Fatalf("Load(%q)=%d want %d", tc.raw, cfg.DigestAudioBitrateKbps, tc.want)
		}
	}

	for _, bad := range []string{"8k", "512k", "bad"} {
		t.Setenv("MCP_AUDIO_BITRATE", bad)
		if _, err := Load(); err == nil {
			t.Fatalf("expected error for MCP_AUDIO_BITRATE=%q", bad)
		}
	}
}

func TestLoadLogLevelAndFormat(t *testing.T) {
	cases := []struct {
		level  string
		format string
		wantL  slog.Level
		wantF  string
	}{
		{"", "", slog.LevelInfo, "json"},
		{"debug", "json", slog.LevelDebug, "json"},
		{"DEBUG", "Text", slog.LevelDebug, "text"},
		{"info", "JSON", slog.LevelInfo, "json"},
		{"warn", "text", slog.LevelWarn, "text"},
		{"error", "json", slog.LevelError, "json"},
		{" debug ", " text ", slog.LevelDebug, "text"},
	}
	for _, tc := range cases {
		t.Run(tc.level+"/"+tc.format, func(t *testing.T) {
			t.Setenv("MCP_LOG_LEVEL", tc.level)
			t.Setenv("MCP_LOG_FORMAT", tc.format)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load(%q,%q): %v", tc.level, tc.format, err)
			}
			if cfg.LogLevel != tc.wantL {
				t.Fatalf("LogLevel=%v want %v", cfg.LogLevel, tc.wantL)
			}
			if cfg.LogFormat != tc.wantF {
				t.Fatalf("LogFormat=%q want %q", cfg.LogFormat, tc.wantF)
			}
		})
	}
}

func TestLoadRejectsBadLogLevelAndFormat(t *testing.T) {
	t.Setenv("MCP_LOG_LEVEL", "verbose")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for bad MCP_LOG_LEVEL")
	}
	t.Setenv("MCP_LOG_LEVEL", "")
	t.Setenv("MCP_LOG_FORMAT", "yaml")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for bad MCP_LOG_FORMAT")
	}
}
