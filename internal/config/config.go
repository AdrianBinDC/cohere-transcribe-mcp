// Package config loads process settings from the environment.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds runtime settings for the MCP HTTP server and Cohere upstream.
type Config struct {
	Listen        string
	BaseURL       string
	Model         string
	AudioRoot     string
	MaxInFlight   int
	HTTPTimeout   time.Duration
	MaxDurationS  float64
	MaxFileSizeMB int64
}

// Load reads configuration from environment variables with safe defaults.
func Load() (Config, error) {
	cfg := Config{
		Listen:        getenv("MCP_LISTEN", ":8084"),
		BaseURL:       strings.TrimRight(getenv("COHERE_BASE_URL", "http://127.0.0.1:8011"), "/"),
		Model:         getenv("COHERE_MODEL", "cohere-nano"),
		AudioRoot:     getenv("MCP_AUDIO_ROOT", ""),
		MaxInFlight:   getenvInt("MCP_MAX_IN_FLIGHT", 8),
		HTTPTimeout:   time.Duration(getenvInt("MCP_HTTP_TIMEOUT_S", 600)) * time.Second,
		MaxDurationS:  getenvFloat("MCP_MAX_DURATION_S", 3900),
		MaxFileSizeMB: int64(getenvInt("MCP_MAX_FILE_SIZE_MB", 700)),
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
