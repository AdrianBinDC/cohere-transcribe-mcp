// Package summarizer talks to a local OpenAI-compatible chat-completions endpoint.
package summarizer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client calls /v1/chat/completions with thinking disabled.
type Client struct {
	BaseURL    string
	Model      string
	APIKey     string
	HTTPClient *http.Client
}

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

// ResolveModel returns override, c.Model, or the first model listed by GET /v1/models.
func (c *Client) ResolveModel(ctx context.Context, override string) (string, error) {
	if m := strings.TrimSpace(override); m != "" {
		return m, nil
	}
	if m := strings.TrimSpace(c.Model); m != "" {
		return m, nil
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
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("summarizer: models unreachable at %s (set MCP_SUMMARIZER_MODEL): %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("summarizer: models %d from %s (body=%s)", resp.StatusCode, endpoint, truncate(string(raw), 200))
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
			return id, nil
		}
	}
	return "", fmt.Errorf("summarizer: no models returned by %s (set MCP_SUMMARIZER_MODEL)", endpoint)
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
	return c.Chat(ctx, model, messages, 900)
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
	return c.Chat(ctx, model, messages, 700)
}

// Chat sends one chat-completions request with thinking disabled.
func (c *Client) Chat(ctx context.Context, model string, messages []Message, maxTokens int) (string, error) {
	if strings.TrimSpace(c.BaseURL) == "" {
		return "", fmt.Errorf("summarizer: empty BaseURL (set MCP_SUMMARIZER_BASE_URL)")
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return "", fmt.Errorf("summarizer: empty model (set MCP_SUMMARIZER_MODEL)")
	}
	payload := map[string]any{
		"model":       model,
		"messages":    messages,
		"max_tokens":  maxTokens,
		"temperature": 0,
		"chat_template_kwargs": map[string]any{
			"enable_thinking": false,
		},
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("summarizer: encode request: %w", err)
	}

	endpoint := c.chatURL()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", fmt.Errorf("summarizer: request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("summarizer: upstream unreachable at %s: %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("summarizer: upstream %d from %s (body=%s)", resp.StatusCode, endpoint, truncate(string(raw), 200))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("summarizer: decode response: %w", err)
	}
	if len(out.Choices) == 0 {
		return "", fmt.Errorf("summarizer: empty choices")
	}
	content := strings.TrimSpace(out.Choices[0].Message.Content)
	if content == "" {
		return "", fmt.Errorf("summarizer: empty response content")
	}
	return content, nil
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

func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
