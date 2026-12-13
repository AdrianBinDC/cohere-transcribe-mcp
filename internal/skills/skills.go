// Package skills embeds Agent Skills served over the MCP Skills extension.
package skills

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"strings"
)

const (
	// ExtensionID is the MCP Skills extension identifier.
	ExtensionID = "io.modelcontextprotocol/skills"
	// SkillName is the frontmatter name / directory of the shipped skill.
	SkillName = "cohere-transcribe"
	// SkillMDURI is the resource URI of the shipped skill's SKILL.md.
	SkillMDURI = "skill://" + SkillName + "/SKILL.md"
	// CacheTTLMs is the freshness hint returned by skills/list and skills/get.
	CacheTTLMs = 300_000
)

//go:embed cohere-transcribe/SKILL.md
var skillFS embed.FS

// Resource is one file in a skill manifest (URI + digest + size).
type Resource struct {
	URI    string `json:"uri"`
	Digest string `json:"digest"`
	Size   int    `json:"size"`
}

// Entry is a skills/list or skills/get skill record.
type Entry struct {
	URI         string         `json:"uri"`
	Frontmatter map[string]any `json:"frontmatter"`
	Resources   []Resource     `json:"resources"`
}

// File holds the bytes served for a skill resource URI.
type File struct {
	URI      string
	MIMEType string
	Bytes    []byte
	Digest   string
	Size     int
}

var (
	filesByURI map[string]File
	entry      Entry
)

func init() {
	filesByURI = make(map[string]File)
	data, err := skillFS.ReadFile("cohere-transcribe/SKILL.md")
	if err != nil {
		panic(fmt.Sprintf("skills: embed SKILL.md: %v", err))
	}
	frontmatter, err := parseFrontmatter(data)
	if err != nil {
		panic(fmt.Sprintf("skills: frontmatter: %v", err))
	}
	name, _ := frontmatter["name"].(string)
	if name != SkillName {
		panic(fmt.Sprintf("skills: frontmatter name %q != directory %q", name, SkillName))
	}
	if _, ok := frontmatter["description"].(string); !ok || frontmatter["description"] == "" {
		panic("skills: frontmatter description required")
	}

	sum := sha256.Sum256(data)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	f := File{
		URI:      SkillMDURI,
		MIMEType: "text/markdown",
		Bytes:    data,
		Digest:   digest,
		Size:     len(data),
	}
	filesByURI[SkillMDURI] = f
	entry = Entry{
		URI:         SkillMDURI,
		Frontmatter: frontmatter,
		Resources: []Resource{{
			URI:    SkillMDURI,
			Digest: digest,
			Size:   len(data),
		}},
	}

	// Keep embed.FS walk available for future supporting files under the skill dir.
	_ = fs.WalkDir(skillFS, "cohere-transcribe", func(path string, d fs.DirEntry, err error) error {
		return err
	})
}

// List returns every skill entry this server publishes.
func List() []Entry {
	return []Entry{entry}
}

// Get returns the skill entry for uri, or false if unknown.
func Get(uri string) (Entry, bool) {
	if uri == entry.URI {
		return entry, true
	}
	return Entry{}, false
}

// Read returns the file bytes for a skill resource URI.
func Read(uri string) (File, bool) {
	f, ok := filesByURI[uri]
	return f, ok
}

// AllFiles returns every skill resource file (for resource registration).
func AllFiles() []File {
	out := make([]File, 0, len(filesByURI))
	for _, f := range filesByURI {
		out = append(out, f)
	}
	return out
}

func parseFrontmatter(data []byte) (map[string]any, error) {
	const delim = "---"
	text := string(data)
	if !strings.HasPrefix(text, delim+"\n") {
		return nil, fmt.Errorf("missing opening frontmatter delimiter")
	}
	rest := text[len(delim)+1:]
	end := strings.Index(rest, "\n"+delim+"\n")
	if end < 0 {
		return nil, fmt.Errorf("missing closing frontmatter delimiter")
	}
	block := rest[:end]
	out := make(map[string]any)
	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			return nil, fmt.Errorf("invalid frontmatter line %q", line)
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if key == "" {
			return nil, fmt.Errorf("empty frontmatter key")
		}
		out[key] = val
	}
	return out, nil
}
