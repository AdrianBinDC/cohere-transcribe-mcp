package transcribe

import "testing"

func TestCacheKeyStableAndSeparated(t *testing.T) {
	a := CacheKey("abc", "cohere-nano", "", "")
	b := CacheKey("abc", "cohere-nano", "", "")
	if a != b {
		t.Fatalf("unstable key")
	}
	if CacheKey("abc", "cohere", "", "") == a {
		t.Fatal("model should change key")
	}
	if CacheKey("abc", "cohere-nano", "en", "") == a {
		t.Fatal("language should change key")
	}
	if CacheKey("abc", "cohere-nano", "", "clean") == a {
		t.Fatal("mode should change key")
	}
	// Trim; empty stays empty — whitespace-only language == omitted.
	if CacheKey("abc", "cohere-nano", "  ", "") != a {
		t.Fatal("trimmed empty language should match omitted")
	}
}
