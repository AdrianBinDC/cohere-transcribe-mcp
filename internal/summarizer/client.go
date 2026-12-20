// Package summarizer talks to a local OpenAI-compatible chat-completions endpoint.
package summarizer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/AdrianBinDC/cohere-transcribe-mcp/internal/logging"
)

type thinkingMode int

const (
	thinkingDisableKwargs thinkingMode = iota
	thinkingReasoningEffortLow
	thinkingNone
)

// Client calls /v1/chat/completions with thinking disabled.
type Client struct {
	BaseURL    string
	Model      string
	APIKey     string
	HTTPClient *http.Client
	Log        *slog.Logger

	mu            sync.Mutex
	resolvedModel string
	thinkingMode  thinkingMode
}

func (c *Client) logger() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

type unreachableError struct {
	prefix string
	err    error
}

func (e *unreachableError) Error() string {
	return e.prefix + " " + logging.ErrKind(e.err)
}

func (e *unreachableError) Unwrap() error { return e.err }

// Message is one chat-completions message.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Sentence is one numbered timed sentence presented to the keep-range chooser.
type Sentence struct {
	Index int
	Start float64
	End   float64
	Text  string
}

// KeepSelection is one raw keep entry returned by the summarizer.
type KeepSelection struct {
	First      int     `json:"first"`
	Last       int     `json:"last"`
	HasIndices bool    `json:"-"`
	Start      float64 `json:"start"`
	End        float64 `json:"end"`
	Reason     string  `json:"reason"`
}

// ResolveModel returns override, c.Model, a cached auto-detected model, or the first model listed by GET /v1/models.
func (c *Client) ResolveModel(ctx context.Context, override string) (string, error) {
	if m := strings.TrimSpace(override); m != "" {
		return m, nil
	}
	if m := strings.TrimSpace(c.Model); m != "" {
		return m, nil
	}
	c.mu.Lock()
	cached := c.resolvedModel
	c.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	if strings.TrimSpace(c.BaseURL) == "" {
		return "", fmt.Errorf("summarizer: empty BaseURL (set MCP_SUMMARIZER_BASE_URL)")
	}
	endpoint := c.modelsURL()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("summarizer: models request: %w", err)
	}
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	doStart := time.Now()
	resp, err := c.httpClient().Do(req)
	doMs := time.Since(doStart).Milliseconds()
	if err != nil {
		c.logger().Warn("summarizer models", "duration_ms", doMs, "error_kind", logging.ErrKind(err))
		return "", &unreachableError{prefix: "summarizer: models unreachable:", err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.logger().Warn("summarizer models", "status", resp.StatusCode, "body_bytes", len(raw), "duration_ms", doMs, "error_kind", "upstream_status")
		return "", fmt.Errorf("summarizer: models status %d (body_bytes=%d)", resp.StatusCode, len(raw))
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("summarizer: decode models: %w", err)
	}
	for _, item := range parsed.Data {
		if id := strings.TrimSpace(item.ID); id != "" {
			c.mu.Lock()
			c.resolvedModel = id
			c.mu.Unlock()
			c.logger().Debug("summarizer models", "status", resp.StatusCode, "duration_ms", doMs, "body_bytes", len(raw), "model_count", len(parsed.Data))
			return id, nil
		}
	}
	c.logger().Debug("summarizer models", "status", resp.StatusCode, "duration_ms", doMs, "body_bytes", len(raw), "model_count", len(parsed.Data))
	return "", fmt.Errorf("summarizer: no models returned (set MCP_SUMMARIZER_MODEL)")
}

// FullSummary summarizes the original transcript before any audio is cut.
func (c *Client) FullSummary(ctx context.Context, model, transcript string) (string, error) {
	messages := []Message{
		{
			Role:    "system",
			Content: "You write clear, plain summaries. Do not invent facts. Ignore ads and sponsor reads.",
		},
		{
			Role: "user",
			Content: "Summarize this transcript before any audio is cut.\n" +
				"Write a short overview, then one short section for each main topic or story.\n" +
				"For each topic, state the main claim and its key detail.\n\n" +
				transcript,
		},
	}
	return c.Chat(ctx, model, messages, 2048)
}

// ChooseKeepRanges asks the summarizer to select timed sentences to keep for a tight cut.
func (c *Client) ChooseKeepRanges(ctx context.Context, model, fullSummary string, sentences []Sentence) ([]KeepSelection, error) {
	if len(sentences) == 0 {
		return nil, fmt.Errorf("summarizer: no sentences to choose from")
	}
	var lines strings.Builder
	for _, s := range sentences {
		fmt.Fprintf(&lines, "%03d %.2f-%.2f | %s\n", s.Index, s.Start, s.End, s.Text)
	}
	messages := []Message{
		{
			Role:    "system",
			Content: "Return JSON only. No markdown.",
		},
		{
			Role: "user",
			Content: "Choose which timed sentences to keep for an abbreviated audio file.\n" +
				"Use the summary below to decide what matters.\n" +
				"Keep the show. Drop ads, sponsor reads, long previews, and filler.\n" +
				"Prefer a tight cut: keep each main claim and its key detail, and drop most setup.\n" +
				"A short hello at the start and a short goodbye at the end may stay.\n" +
				"Return a JSON array of objects with keys: first, last, reason.\n" +
				"first and last are sentence numbers from the list.\n" +
				"reason must be one short plain sentence.\n" +
				"Keep ranges in time order. Do not overlap them.\n\n" +
				"SUMMARY:\n" + fullSummary + "\n\nSENTENCES:\n" + lines.String(),
		},
	}
	raw, err := c.Chat(ctx, model, messages, 4096)
	if err != nil {
		return nil, err
	}
	return ParseKeepSelections(raw)
}

// AbbreviatedSummary summarizes the kept transcript text.
func (c *Client) AbbreviatedSummary(ctx context.Context, model, keptText string) (string, error) {
	messages := []Message{
		{
			Role:    "system",
			Content: "You write clear, plain summaries. Do not invent facts. Ignore ads.",
		},
		{
			Role: "user",
			Content: "Summarize this abbreviated transcript of the kept material.\n" +
				"Write a short overview, then one short bullet for each main idea still present.\n\n" +
				keptText,
		},
	}
	return c.Chat(ctx, model, messages, 1024)
}

// ClipChoice is one contiguous sentence range selected for a clip.
type ClipChoice struct {
	First  int    `json:"first"`
	Last   int    `json:"last"`
	Reason string `json:"reason"`
}

// ClipVerdict is the verification result for a candidate clip range.
type ClipVerdict struct {
	Match    bool   `json:"match"`
	First    int    `json:"first"`
	Last     int    `json:"last"`
	Reason   string `json:"reason"`
	HasRange bool   `json:"-"`
}

// ChooseClipRange asks the local model to select one contiguous sentence range.
func (c *Client) ChooseClipRange(ctx context.Context, model, query string, sentences []Sentence, maxDurationS float64, anchorFirst, anchorLast int, hasAnchor bool) (ClipChoice, error) {
	if len(sentences) == 0 {
		return ClipChoice{}, fmt.Errorf("summarizer: no sentences to choose from")
	}
	var lines strings.Builder
	for _, s := range sentences {
		fmt.Fprintf(&lines, "%03d %.2f-%.2f | %s\n", s.Index, s.Start, s.End, s.Text)
	}
	hint := "No lexical anchor was found."
	if hasAnchor {
		hint = fmt.Sprintf("A lexical quote check suggested sentences %d through %d. Treat that as a hint, not a final answer.", anchorFirst, anchorLast)
	}
	capNote := "There is no duration cap."
	if maxDurationS > 0 {
		capNote = fmt.Sprintf("Prefer a clip no longer than about %.0f seconds when the match still fits.", maxDurationS)
	}
	messages := []Message{
		{Role: "system", Content: "Return JSON only. No markdown."},
		{Role: "user", Content: "Choose the smallest contiguous range of timed sentences that matches the request.\n" +
			"If one sentence contains the requested quote or claim, return that one sentence.\n" +
			"Do not include setup, introductions, examples, or later restatements.\n" +
			"Add a neighboring sentence only when the matching sentence is incomplete without it.\n" +
			"Return a JSON object with keys: first, last, reason.\n" +
			"first and last are sentence numbers from the list.\n" +
			"reason must be one short plain sentence.\n" +
			capNote + "\n" + hint + "\n\nREQUEST:\n" + query + "\n\nSENTENCES:\n" + lines.String()},
	}
	raw, err := c.Chat(ctx, model, messages, 400)
	if err != nil {
		return ClipChoice{}, err
	}
	return ParseClipChoice(raw)
}

// VerifyClipRange asks the local model to check relevance and refine boundaries.
func (c *Client) VerifyClipRange(ctx context.Context, model, query string, sentences []Sentence, first, last int) (ClipVerdict, error) {
	if len(sentences) == 0 {
		return ClipVerdict{}, fmt.Errorf("summarizer: no sentences to verify")
	}
	var lines strings.Builder
	for _, s := range sentences {
		fmt.Fprintf(&lines, "%03d %.2f-%.2f | %s\n", s.Index, s.Start, s.End, s.Text)
	}
	messages := []Message{
		{Role: "system", Content: "Return JSON only. No markdown."},
		{Role: "user", Content: "Check whether this candidate clip matches the request.\n" +
			"The candidate currently covers sentences " + fmt.Sprintf("%d through %d", first, last) + ".\n" +
			"Return a JSON object with keys: match, first, last, reason.\n" +
			"match is true only when the candidate is about the request.\n" +
			"Shrink first and last to the smallest span that still matches the request.\n" +
			"Remove setup, introductions, examples, and later restatements.\n" +
			"Keep a neighboring sentence only when the matching sentence is incomplete without it.\n" +
			"The kept span must still start and end on complete sentences.\n" +
			"reason must be one short plain sentence.\n\nREQUEST:\n" + query + "\n\nSENTENCES:\n" + lines.String()},
	}
	raw, err := c.Chat(ctx, model, messages, 400)
	if err != nil {
		return ClipVerdict{}, err
	}
	return ParseClipVerdict(raw)
}

// ParseClipChoice extracts a clip selection from model JSON.
func ParseClipChoice(raw string) (ClipChoice, error) {
	cleaned := stripCodeFence(strings.TrimSpace(raw))
	snippet, err := extractJSONPayload(cleaned)
	if err != nil {
		return ClipChoice{}, fmt.Errorf("summarizer: parse clip choice: %w", err)
	}
	var choice ClipChoice
	if err := json.Unmarshal([]byte(snippet), &choice); err != nil {
		return ClipChoice{}, fmt.Errorf("summarizer: decode clip choice: %w", err)
	}
	choice.Reason = strings.TrimSpace(choice.Reason)
	return choice, nil
}

// ParseClipVerdict extracts a verification result from model JSON.
func ParseClipVerdict(raw string) (ClipVerdict, error) {
	cleaned := stripCodeFence(strings.TrimSpace(raw))
	snippet, err := extractJSONPayload(cleaned)
	if err != nil {
		return ClipVerdict{}, fmt.Errorf("summarizer: parse clip verdict: %w", err)
	}
	var fields struct {
		Match  *bool  `json:"match"`
		First  *int   `json:"first"`
		Last   *int   `json:"last"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(snippet), &fields); err != nil {
		return ClipVerdict{}, fmt.Errorf("summarizer: decode clip verdict: %w", err)
	}
	if fields.Match == nil {
		return ClipVerdict{}, fmt.Errorf("summarizer: clip verdict missing match")
	}
	v := ClipVerdict{Match: *fields.Match, Reason: strings.TrimSpace(fields.Reason)}
	if fields.First != nil && fields.Last != nil {
		v.First = *fields.First
		v.Last = *fields.Last
		v.HasRange = true
	}
	return v, nil
}

const maxChatTokens = 16384

// Chat sends one chat-completions request with thinking disabled.
//
// Reasoning models can spend the whole max_tokens budget on reasoning
// before emitting any content, returning finish_reason "length" with
// empty content. On that signal, retry with a doubled budget (up to
// maxChatTokens) instead of failing the digest.
func (c *Client) Chat(ctx context.Context, model string, messages []Message, maxTokens int) (string, error) {
	if strings.TrimSpace(c.BaseURL) == "" {
		return "", fmt.Errorf("summarizer: empty BaseURL (set MCP_SUMMARIZER_BASE_URL)")
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return "", fmt.Errorf("summarizer: empty model (set MCP_SUMMARIZER_MODEL)")
	}
	for {
		c.mu.Lock()
		mode := c.thinkingMode
		c.mu.Unlock()

		content, finishReason, reasoningTokens, statusCode, err := c.chatOnce(ctx, model, messages, maxTokens, mode)
		if err != nil {
			if statusCode == http.StatusBadRequest {
				switch mode {
				case thinkingDisableKwargs:
					c.mu.Lock()
					c.thinkingMode = thinkingReasoningEffortLow
					c.mu.Unlock()
					c.logger().Warn("summarizer rejected enable_thinking; switching to reasoning_effort=low", "model", model)
					continue
				case thinkingReasoningEffortLow:
					c.mu.Lock()
					c.thinkingMode = thinkingNone
					c.mu.Unlock()
					c.logger().Warn("summarizer rejected reasoning_effort=low; switching to minimal payload", "model", model)
					continue
				}
			}
			return "", err
		}
		if mode == thinkingDisableKwargs && reasoningTokens > 0 {
			c.mu.Lock()
			c.thinkingMode = thinkingReasoningEffortLow
			c.mu.Unlock()
			c.logger().Info("summarizer ignored enable_thinking=false; switching to reasoning_effort=low", "model", model, "reasoning_tokens", reasoningTokens)
		}
		if content != "" {
			return content, nil
		}
		if finishReason != "length" || maxTokens >= maxChatTokens {
			return "", fmt.Errorf("summarizer: empty response content (finish_reason=%s)", finishReason)
		}
		c.logger().Warn("summarizer chat truncated, retrying with larger budget", "model", model, "max_tokens", maxTokens, "message_count", len(messages))
		maxTokens = min(2*maxTokens, maxChatTokens)
	}
}

func (c *Client) chatOnce(ctx context.Context, model string, messages []Message, maxTokens int, mode thinkingMode) (string, string, int, int, error) {
	payload := map[string]any{
		"model":       model,
		"messages":    messages,
		"max_tokens":  maxTokens,
		"temperature": 0,
	}
	switch mode {
	case thinkingDisableKwargs:
		payload["chat_template_kwargs"] = map[string]any{
			"enable_thinking": false,
		}
	case thinkingReasoningEffortLow:
		payload["reasoning_effort"] = "low"
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", "", 0, 0, fmt.Errorf("summarizer: encode request: %w", err)
	}

	endpoint := c.chatURL()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", "", 0, 0, fmt.Errorf("summarizer: request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}

	doStart := time.Now()
	resp, err := c.httpClient().Do(req)
	doMs := time.Since(doStart).Milliseconds()
	if err != nil {
		c.logger().Warn("summarizer chat", "model", model, "max_tokens", maxTokens, "message_count", len(messages), "duration_ms", doMs, "error_kind", logging.ErrKind(err))
		return "", "", 0, 0, &unreachableError{prefix: "summarizer: upstream unreachable:", err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusNotFound {
			c.mu.Lock()
			if c.resolvedModel == model {
				c.resolvedModel = ""
			}
			c.thinkingMode = thinkingDisableKwargs
			c.mu.Unlock()
		}
		c.logger().Warn("summarizer chat", "model", model, "max_tokens", maxTokens, "message_count", len(messages), "status", resp.StatusCode, "body_bytes", len(raw), "duration_ms", doMs, "error_kind", "upstream_status")
		return "", "", 0, resp.StatusCode, fmt.Errorf("summarizer: upstream status %d (body_bytes=%d)", resp.StatusCode, len(raw))
	}
	var out struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens            int `json:"prompt_tokens"`
			CompletionTokens        int `json:"completion_tokens"`
			CompletionTokensDetails struct {
				ReasoningTokens int `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", "", 0, resp.StatusCode, fmt.Errorf("summarizer: decode response: %w", err)
	}
	if len(out.Choices) == 0 {
		return "", "", 0, resp.StatusCode, fmt.Errorf("summarizer: empty choices")
	}
	content := strings.TrimSpace(out.Choices[0].Message.Content)
	reasoningTokens := out.Usage.CompletionTokensDetails.ReasoningTokens
	if content == "" {
		c.logger().Warn("summarizer chat empty content", "model", model, "max_tokens", maxTokens, "message_count", len(messages), "finish_reason", out.Choices[0].FinishReason, "prompt_tokens", out.Usage.PromptTokens, "completion_tokens", out.Usage.CompletionTokens, "reasoning_tokens", reasoningTokens, "status", resp.StatusCode, "duration_ms", doMs, "body_bytes", len(raw))
	} else {
		c.logger().Info("summarizer chat", "model", model, "max_tokens", maxTokens, "message_count", len(messages), "prompt_tokens", out.Usage.PromptTokens, "completion_tokens", out.Usage.CompletionTokens, "reasoning_tokens", reasoningTokens, "finish_reason", out.Choices[0].FinishReason, "duration_ms", doMs, "body_bytes", len(raw))
	}
	return content, out.Choices[0].FinishReason, reasoningTokens, resp.StatusCode, nil
}

// ParseKeepSelections extracts keep selections from raw JSON (with optional fences or wrapper object).
func ParseKeepSelections(raw string) ([]KeepSelection, error) {
	cleaned := stripCodeFence(strings.TrimSpace(raw))
	snippet, err := extractJSONPayload(cleaned)
	if err != nil {
		return nil, fmt.Errorf("summarizer: parse keep ranges: %w", err)
	}

	var items []json.RawMessage
	if strings.HasPrefix(snippet, "[") {
		if err := json.Unmarshal([]byte(snippet), &items); err != nil {
			return nil, fmt.Errorf("summarizer: decode keep array: %w", err)
		}
	} else {
		var wrapper map[string]json.RawMessage
		if err := json.Unmarshal([]byte(snippet), &wrapper); err != nil {
			return nil, fmt.Errorf("summarizer: decode keep object: %w", err)
		}
		for _, k := range []string{"keeps", "ranges", "keep", "keep_ranges", "segments"} {
			if rawArr, ok := wrapper[k]; ok {
				if err := json.Unmarshal(rawArr, &items); err == nil {
					break
				}
			}
		}
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("summarizer: no keep ranges returned")
	}

	selections := make([]KeepSelection, 0, len(items))
	for _, rawItem := range items {
		var fields struct {
			First  *int     `json:"first"`
			Last   *int     `json:"last"`
			Start  *float64 `json:"start"`
			End    *float64 `json:"end"`
			Reason string   `json:"reason"`
		}
		if err := json.Unmarshal(rawItem, &fields); err != nil {
			return nil, fmt.Errorf("summarizer: decode keep item: %w", err)
		}
		sel := KeepSelection{Reason: strings.TrimSpace(fields.Reason)}
		if fields.First != nil && fields.Last != nil {
			sel.First = *fields.First
			sel.Last = *fields.Last
			sel.HasIndices = true
			selections = append(selections, sel)
			continue
		}
		if fields.Start != nil && fields.End != nil {
			sel.Start = *fields.Start
			sel.End = *fields.End
			selections = append(selections, sel)
			continue
		}
	}
	if len(selections) == 0 {
		return nil, fmt.Errorf("summarizer: keep ranges had no usable indices or timestamps")
	}
	return selections, nil
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

func (c *Client) chatURL() string {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if strings.HasSuffix(base, "/chat/completions") {
		return base
	}
	if strings.HasSuffix(base, "/v1") {
		return base + "/chat/completions"
	}
	return base + "/v1/chat/completions"
}

func (c *Client) modelsURL() string {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if strings.HasSuffix(base, "/v1/chat/completions") {
		return strings.TrimSuffix(base, "/chat/completions") + "/models"
	}
	if strings.HasSuffix(base, "/v1") {
		return base + "/models"
	}
	return base + "/v1/models"
}

func stripCodeFence(s string) string {
	if !strings.HasPrefix(s, "```") {
		return s
	}
	if nl := strings.IndexByte(s, '\n'); nl >= 0 {
		s = s[nl+1:]
	}
	s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	return strings.TrimSpace(s)
}

func extractJSONPayload(s string) (string, error) {
	arrStart := strings.IndexByte(s, '[')
	objStart := strings.IndexByte(s, '{')
	if arrStart < 0 && objStart < 0 {
		return "", fmt.Errorf("no JSON object or array found")
	}
	if arrStart >= 0 && (objStart < 0 || arrStart < objStart) {
		end := strings.LastIndexByte(s, ']')
		if end <= arrStart {
			return "", fmt.Errorf("unterminated JSON array")
		}
		return s[arrStart : end+1], nil
	}
	end := strings.LastIndexByte(s, '}')
	if end <= objStart {
		return "", fmt.Errorf("unterminated JSON object")
	}
	return s[objStart : end+1], nil
}
