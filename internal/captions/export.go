package captions

import (
	"context"
	"fmt"
)

// WordCache stores timed words for reuse.
type WordCache interface {
	GetWords(ctx context.Context, key string) ([]Word, bool, error)
	PutWords(ctx context.Context, key string, words []Word) error
}

// WordSource fetches timed words for one audio file.
type WordSource interface {
	Words(ctx context.Context, path, model, language, transcriptMode string) ([]Word, error)
}

// Progress reports coarse caption export stages to the caller (optional).
type Progress func(done, total float64, message string)

// ExportRequest builds captions for one resolved audio file.
type ExportRequest struct {
	Path           string
	ContentHash    string
	Key            string
	Model          string
	Language       string
	TranscriptMode string
	Cache          WordCache
	From           WordSource
	Progress       Progress
}

// ExportResult is the caption payload returned to callers.
type ExportResult struct {
	SRT         string `json:"srt"`
	VTT         string `json:"vtt"`
	CueCount    int    `json:"cue_count"`
	ContentHash string `json:"content_hash,omitempty"`
	CacheHit    bool   `json:"cache_hit,omitempty"`
}

// Export returns SRT and VTT, reusing cached words when present.
func Export(ctx context.Context, req ExportRequest) (*ExportResult, error) {
	if req.From == nil {
		return nil, fmt.Errorf("captions: missing word source")
	}
	var words []Word
	hit := false
	if req.Cache != nil && req.Key != "" {
		cached, ok, err := req.Cache.GetWords(ctx, req.Key)
		if err != nil {
			return nil, err
		}
		if ok {
			words = cached
			hit = true
		}
	}
	if !hit {
		got, err := req.From.Words(ctx, req.Path, req.Model, req.Language, req.TranscriptMode)
		if err != nil {
			return nil, err
		}
		words = got
		if req.Cache != nil && req.Key != "" && len(words) > 0 {
			if err := req.Cache.PutWords(ctx, req.Key, words); err != nil {
				return nil, err
			}
		}
		if req.Progress != nil {
			req.Progress(1, 1, "formatting captions")
		}
	}
	cues := Group(words)
	return &ExportResult{
		SRT:         SRT(cues),
		VTT:         VTT(cues),
		CueCount:    len(cues),
		ContentHash: req.ContentHash,
		CacheHit:    hit,
	}, nil
}
