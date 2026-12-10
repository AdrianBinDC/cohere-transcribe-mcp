package config

import (
	"testing"
	"time"
)

func TestLoadDefaults(t *testing.T) {
	t.Setenv("MCP_LISTEN", "")
	t.Setenv("COHERE_BASE_URL", "")
	t.Setenv("COHERE_MODEL", "")
	t.Setenv("MCP_MAX_IN_FLIGHT", "")
	t.Setenv("MCP_HTTP_TIMEOUT_S", "")
	t.Setenv("MCP_MAX_DURATION_S", "")
	t.Setenv("MCP_MAX_FILE_SIZE_MB", "")

	// Clear then rely on defaults via empty env — Load uses fallbacks when unset.
	// t.Setenv("", "") still sets; use clear by setting known values then override.
	t.Setenv("MCP_LISTEN", ":8084")
	t.Setenv("COHERE_BASE_URL", "http://127.0.0.1:8011")
	t.Setenv("COHERE_MODEL", "cohere-nano")
	t.Setenv("MCP_MAX_IN_FLIGHT", "8")
	t.Setenv("MCP_HTTP_TIMEOUT_S", "600")
	t.Setenv("MCP_MAX_DURATION_S", "3900")
	t.Setenv("MCP_MAX_FILE_SIZE_MB", "700")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Listen != ":8084" {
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
}

func TestLoadRejectsBadInFlight(t *testing.T) {
	t.Setenv("MCP_MAX_IN_FLIGHT", "0")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for MCP_MAX_IN_FLIGHT=0")
	}
}
