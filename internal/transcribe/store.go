package transcribe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"
)

// Entry is one cached transcript row.
type Entry struct {
	Key             string
	Source          string
	ContentHash     string
	Text            string
	DurationSeconds float64
	Language        string
	Model           string
	Chunks          int
}

// Store is the consumer-owned cache port. Nil means caching is disabled.
type Store interface {
	Get(ctx context.Context, key string) (Entry, bool, error)
	Put(ctx context.Context, e Entry) error
}

// CacheKey builds the lookup key from content hash and transcription settings.
// language and transcriptMode are trimmed; empty stays empty (no "auto" default).
func CacheKey(contentHash, model, language, transcriptMode string) string {
	contentHash = strings.TrimSpace(contentHash)
	model = strings.TrimSpace(model)
	language = strings.TrimSpace(language)
	transcriptMode = strings.TrimSpace(transcriptMode)
	sum := sha256.Sum256([]byte(contentHash + "\x00" + model + "\x00" + language + "\x00" + transcriptMode))
	return hex.EncodeToString(sum[:])
}

// hashFile returns the hex SHA-256 of the file at path.
func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("cache hash: %w", err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("cache hash: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
