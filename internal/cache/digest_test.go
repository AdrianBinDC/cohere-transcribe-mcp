package cache

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/digest"
)

func TestDigestCacheRoundTripAndExpiry(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "c.db"), time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	rec := digest.Record{
		FullSummary:        "Full summary of Episode 42.",
		AbbreviatedSummary: "Short summary of Episode 42.",
		KeepRanges: []digest.KeepRange{
			{Start: 1.0, End: 12.5, Reason: "Main claim."},
		},
	}
	if err := db.PutDigest(context.Background(), "digest-1", rec); err != nil {
		t.Fatal(err)
	}
	got, ok, err := db.GetDigest(context.Background(), "digest-1")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if got.FullSummary != rec.FullSummary || got.AbbreviatedSummary != rec.AbbreviatedSummary || len(got.KeepRanges) != 1 || got.KeepRanges[0].End != 12.5 {
		t.Fatalf("got=%#v", got)
	}

	// Expire beyond TTL and ensure miss + row deletion.
	if _, err := db.sql.Exec(`UPDATE digests SET created_at = ? WHERE cache_key = ?`, time.Now().Add(-2*time.Hour).Unix(), "digest-1"); err != nil {
		t.Fatal(err)
	}
	_, ok, err = db.GetDigest(context.Background(), "digest-1")
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("expected miss for expired digest row")
	}
	var n int
	if err := db.sql.QueryRow(`SELECT COUNT(*) FROM digests WHERE cache_key = ?`, "digest-1").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("expired digest row not deleted, n=%d", n)
	}
}
