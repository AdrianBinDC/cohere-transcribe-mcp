package skills

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestListAndReadMatchManifest(t *testing.T) {
	entries := List()
	if len(entries) != 1 {
		t.Fatalf("list len=%d want 1", len(entries))
	}
	e := entries[0]
	if e.URI != SkillMDURI {
		t.Fatalf("uri=%q want %q", e.URI, SkillMDURI)
	}
	if e.Frontmatter["name"] != SkillName {
		t.Fatalf("frontmatter name=%v", e.Frontmatter["name"])
	}
	desc, _ := e.Frontmatter["description"].(string)
	if desc == "" {
		t.Fatal("missing description")
	}
	if len(e.Resources) != 1 {
		t.Fatalf("resources len=%d want 1", len(e.Resources))
	}
	res := e.Resources[0]
	file, ok := Read(res.URI)
	if !ok {
		t.Fatalf("Read(%q) missing", res.URI)
	}
	if file.Size != res.Size {
		t.Fatalf("size mismatch file=%d manifest=%d", file.Size, res.Size)
	}
	sum := sha256.Sum256(file.Bytes)
	wantDigest := "sha256:" + hex.EncodeToString(sum[:])
	if file.Digest != wantDigest || res.Digest != wantDigest {
		t.Fatalf("digest mismatch file=%s manifest=%s computed=%s", file.Digest, res.Digest, wantDigest)
	}
	got, ok := Get(SkillMDURI)
	if !ok || got.URI != e.URI {
		t.Fatalf("Get(%q)=%v ok=%v", SkillMDURI, got, ok)
	}
	if _, ok := Get("skill://missing/SKILL.md"); ok {
		t.Fatal("Get unknown should fail")
	}
}
