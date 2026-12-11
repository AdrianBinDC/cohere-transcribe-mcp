// Package digest orchestrates full summary, keep-range selection, short MP3 cutting, and abbreviated summary.
package digest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DefaultAudioTTL is the default lifetime for short-lived abbreviated MP3 files.
const DefaultAudioTTL = 30 * time.Minute

// AudioStore manages short-lived MP3 files on disk and removes expired files.
type AudioStore struct {
	Dir string
	TTL time.Duration
	Now func() time.Time
}

// NewAudioStore returns an AudioStore rooted at dir with ttl (defaults to 30 minutes).
func NewAudioStore(dir string, ttl time.Duration) *AudioStore {
	if ttl <= 0 {
		ttl = DefaultAudioTTL
	}
	return &AudioStore{
		Dir: dir,
		TTL: ttl,
		Now: time.Now,
	}
}

func (a *AudioStore) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *AudioStore) ttl() time.Duration {
	if a.TTL > 0 {
		return a.TTL
	}
	return DefaultAudioTTL
}

// Path returns the deterministic MP3 path for a digest cache key.
func (a *AudioStore) Path(key string) string {
	return filepath.Join(a.Dir, key+".mp3")
}

// LookupPath returns path and expiry if that MP3 is present and fresh.
// If the file is expired, it is deleted and LookupPath returns ok=false.
func (a *AudioStore) LookupPath(path string) (string, time.Time, bool) {
	if strings.TrimSpace(a.Dir) == "" || strings.TrimSpace(path) == "" {
		return "", time.Time{}, false
	}
	absDir, err := filepath.Abs(a.Dir)
	if err != nil {
		return "", time.Time{}, false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", time.Time{}, false
	}
	rel, err := filepath.Rel(absDir, absPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", time.Time{}, false
	}
	return a.lookupFile(absPath)
}

// Lookup returns the cached MP3 path and expiry if present and fresh.
// If the file is expired, it is deleted and Lookup returns ok=false.
func (a *AudioStore) Lookup(key string) (string, time.Time, bool) {
	if strings.TrimSpace(a.Dir) == "" || strings.TrimSpace(key) == "" {
		return "", time.Time{}, false
	}
	return a.lookupFile(a.Path(key))
}

func (a *AudioStore) lookupFile(p string) (string, time.Time, bool) {
	info, err := os.Stat(p)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return "", time.Time{}, false
	}
	expiresAt := info.ModTime().Add(a.ttl())
	if !a.now().Before(expiresAt) {
		_ = os.Remove(p)
		return "", time.Time{}, false
	}
	return p, expiresAt, true
}

// ExpiresAt returns when the MP3 at path will expire.
func (a *AudioStore) ExpiresAt(path string) time.Time {
	if info, err := os.Stat(path); err == nil {
		return info.ModTime().Add(a.ttl())
	}
	return a.now().Add(a.ttl())
}

// CleanupExpired deletes MP3 files in Dir and its subdirectories that have reached or passed TTL.
func (a *AudioStore) CleanupExpired() (int, error) {
	if strings.TrimSpace(a.Dir) == "" {
		return 0, nil
	}
	if _, err := os.Stat(a.Dir); err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	now := a.now()
	ttl := a.ttl()
	removed := 0
	var dirs []string
	err := filepath.WalkDir(a.Dir, func(path string, ent os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if ent.IsDir() {
			if path != a.Dir {
				dirs = append(dirs, path)
			}
			return nil
		}
		if !strings.HasSuffix(ent.Name(), ".mp3") {
			return nil
		}
		info, err := ent.Info()
		if err != nil {
			return nil
		}
		if !now.Before(info.ModTime().Add(ttl)) {
			if err := os.Remove(path); err == nil {
				removed++
			}
		}
		return nil
	})
	if err != nil {
		return removed, err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i])
	}
	return removed, nil
}

// StartSweeper periodically removes expired MP3 files until ctx is canceled.
func (a *AudioStore) StartSweeper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = a.CleanupExpired()
			}
		}
	}()
}
