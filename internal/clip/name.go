package clip

import (
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"strings"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/media"
)

const (
	maxPodcastSlug = 48
	maxEpisodeSlug = 64
	maxClipSlug    = 42
	maxClipWords   = 6
)

var genericDirNames = map[string]bool{
	"tmp":       true,
	"temp":      true,
	"downloads": true,
	"audio":     true,
	"media":     true,
	"data":      true,
}

// EpisodeNames holds display names and filesystem-safe slugs for one episode.
type EpisodeNames struct {
	PodcastName string
	EpisodeName string
	PodcastSlug string
	EpisodeSlug string
}

// AudioNames is the directory layout for one clip MP3 under the audio root.
type AudioNames struct {
	Podcast  string
	Episode  string
	Filename string
}

// RelativePath returns podcast/episode/filename under the audio root.
func (n AudioNames) RelativePath() string {
	return filepath.Join(n.Podcast, n.Episode, n.Filename)
}

// ResolveEpisodeNames chooses display names and ASCII slugs using caller hints first,
// then container tags, then source path/URL fallbacks.
func ResolveEpisodeNames(tags media.Tags, sourceHint, podcastHint, episodeHint string) EpisodeNames {
	podcastName := firstNonEmptySlugSource(
		podcastHint,
		tags.Show,
		tags.Album,
		tags.AlbumArtist,
		tags.Artist,
		localParentName(sourceHint),
		"podcast",
	)
	episodeName := firstNonEmptySlugSource(
		episodeHint,
		tags.Title,
		sourceStem(sourceHint),
		"episode",
	)
	podcastSlug := Slugify(podcastName, maxPodcastSlug)
	if podcastSlug == "" {
		podcastSlug = "podcast"
	}
	episodeSlug := Slugify(episodeName, maxEpisodeSlug)
	if episodeSlug == "" {
		episodeSlug = "episode"
	}
	return EpisodeNames{
		PodcastName: podcastName,
		EpisodeName: episodeName,
		PodcastSlug: podcastSlug,
		EpisodeSlug: episodeSlug,
	}
}

// NameClip builds podcast and episode folders plus a readable MP3 filename.
// unique should be the clip cache key hex so all 8 suffix characters are hash entropy.
func NameClip(podcastSlug, episodeSlug, clipText, query string, start, end float64, unique string) AudioNames {
	podcast := Slugify(podcastSlug, maxPodcastSlug)
	if podcast == "" {
		podcast = "podcast"
	}
	episode := Slugify(episodeSlug, maxEpisodeSlug)
	if episode == "" {
		episode = "episode"
	}
	clipSlug := slugWords(clipText, maxClipWords, maxClipSlug)
	if clipSlug == "" {
		clipSlug = slugWords(query, maxClipWords, maxClipSlug)
	}
	if clipSlug == "" {
		clipSlug = Slugify(fmt.Sprintf("clip-%.0f-%.0f", start, end), maxClipSlug)
	}
	if clipSlug == "" {
		clipSlug = "clip"
	}
	name := podcast + "-" + episode + "-" + clipSlug
	if suffix := shortID(unique); suffix != "" {
		name += "-" + suffix
	}
	return AudioNames{
		Podcast:  podcast,
		Episode:  episode,
		Filename: name + ".mp3",
	}
}

// Slugify produces a lowercase ASCII [a-z0-9-] slug bounded to maxLen bytes.
func Slugify(s string, maxLen int) string {
	var b strings.Builder
	prevHyphen := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteByte(byte(r))
			prevHyphen = false
			continue
		}
		if b.Len() == 0 || prevHyphen {
			continue
		}
		b.WriteByte('-')
		prevHyphen = true
	}
	out := strings.Trim(b.String(), "-")
	if maxLen > 0 {
		out = trimSlug(out, maxLen)
	}
	return out
}

func firstNonEmptySlugSource(values ...string) string {
	fallback := "item"
	if len(values) > 0 {
		fallback = values[len(values)-1]
		values = values[:len(values)-1]
	}
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v != "" && Slugify(v, 0) != "" {
			return v
		}
	}
	return fallback
}

func localParentName(sourceHint string) string {
	sourceHint = strings.TrimSpace(sourceHint)
	if sourceHint == "" || isHTTP(sourceHint) {
		return ""
	}
	parent := filepath.Base(filepath.Dir(sourceHint))
	if parent == "." || parent == string(filepath.Separator) || parent == "" {
		return ""
	}
	if genericDirNames[strings.ToLower(parent)] {
		return ""
	}
	return parent
}

func sourceStem(sourceHint string) string {
	sourceHint = strings.TrimSpace(sourceHint)
	if sourceHint == "" {
		return ""
	}
	base := sourceHint
	if isHTTP(sourceHint) {
		u, err := url.Parse(sourceHint)
		if err != nil {
			return ""
		}
		base = path.Base(u.Path)
		if unescaped, err := url.PathUnescape(base); err == nil && unescaped != "" {
			base = unescaped
		}
	} else {
		base = filepath.Base(sourceHint)
	}
	if ext := path.Ext(base); ext != "" {
		base = strings.TrimSuffix(base, ext)
	}
	if base == "" || base == "." || base == "/" {
		return ""
	}
	return base
}

func isHTTP(s string) bool {
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

func slugWords(s string, maxWords, maxLen int) string {
	full := Slugify(s, 0)
	if full == "" {
		return ""
	}
	parts := strings.Split(full, "-")
	if maxWords > 0 && len(parts) > maxWords {
		parts = parts[:maxWords]
	}
	return trimSlug(strings.Join(parts, "-"), maxLen)
}

func trimSlug(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	// s is strictly ASCII from Slugify, so byte indexing never splits UTF-8 runes.
	s = s[:maxLen]
	if i := strings.LastIndex(s, "-"); i >= 8 {
		s = s[:i]
	}
	return strings.Trim(s, "-")
}

func shortID(unique string) string {
	unique = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(unique)), "clip-")
	var b strings.Builder
	for i := 0; i < len(unique) && b.Len() < 8; i++ {
		c := unique[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
		}
	}
	return b.String()
}
