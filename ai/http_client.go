package ai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"aipmc/u"
)

// Backend is one fully resolved AI request target. Endpoint is the complete
// URL (including /chat/completions, /embeddings, or a gateway invoke path).
type Backend struct {
	Endpoint   string
	Model      string
	APIKey     string
	Headers    map[string]string
	HTTPClient *http.Client
}

// Client implements Embedder, Summarizer, and Searcher via an
// OpenAI-compatible HTTP API (llama.cpp server, Ollama, OpenAI, etc.).
type Client struct {
	chat      *Backend
	embedding *Backend
}

// NewClient returns a Client ready to use.
// embeddingEndpoint can be empty to use the same endpoint as chat.
func NewClient(endpoint, embeddingEndpoint, model, chatModel, apiKey string) *Client {
	if embeddingEndpoint == "" {
		embeddingEndpoint = endpoint
	}
	httpClient := u.NewModelHTTPClient(600 * time.Second)
	var chat, embedding *Backend
	if endpoint != "" {
		chat = &Backend{
			Endpoint:   endpoint + "/chat/completions",
			Model:      chatModel,
			APIKey:     apiKey,
			HTTPClient: httpClient,
		}
	}
	if embeddingEndpoint != "" {
		embedding = &Backend{
			Endpoint:   embeddingEndpoint + "/embeddings",
			Model:      model,
			APIKey:     apiKey,
			HTTPClient: httpClient,
		}
	}
	return NewClientWithBackends(chat, embedding)
}

// NewClientWithBackends builds a client from already-resolved chat and
// embedding targets. Nil or endpoint-less backends stay disabled.
func NewClientWithBackends(chat, embedding *Backend) *Client {
	httpClient := u.NewModelHTTPClient(600 * time.Second)
	return &Client{
		chat:      normalizeBackend(chat, httpClient),
		embedding: normalizeBackend(embedding, httpClient),
	}
}

func normalizeBackend(b *Backend, defaultHTTP *http.Client) *Backend {
	if b == nil || strings.TrimSpace(b.Endpoint) == "" {
		return nil
	}
	cp := *b
	if len(b.Headers) > 0 {
		cp.Headers = make(map[string]string, len(b.Headers))
		for k, v := range b.Headers {
			cp.Headers[k] = v
		}
	}
	if cp.HTTPClient == nil {
		cp.HTTPClient = defaultHTTP
	}
	return &cp
}

// Enabled reports whether the client is configured with an endpoint.
func (c *Client) Enabled() bool { return c != nil && c.chat != nil }

// EmbeddingEnabled reports whether the client has a configured embedding
// backend. Embedding-only clients are valid even when chat is not configured.
func (c *Client) EmbeddingEnabled() bool { return c != nil && c.embedding != nil }

// Embed calls the /embeddings endpoint. Uses embeddingEndpoint.
func (c *Client) Embed(texts []string) ([][]float64, error) {
	if c == nil || c.embedding == nil {
		return nil, fmt.Errorf("AI not configured: set ai_endpoint in .pmai/config.json")
	}
	body := map[string]any{"model": c.embedding.Model, "input": texts}
	resp, err := c.embedding.post(body)
	if err != nil {
		return nil, err
	}
	var result struct {
		Data []struct {
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp, &result); err != nil {
		return nil, fmt.Errorf("parse embeddings response: %w", err)
	}
	out := make([][]float64, len(result.Data))
	for i, d := range result.Data {
		out[i] = d.Embedding
	}
	return out, nil
}

// Summarize calls the /chat/completions endpoint.
func (c *Client) Summarize(text, instruction string) (string, error) {
	if c == nil || c.chat == nil {
		return "", fmt.Errorf("AI not configured")
	}
	messages := []map[string]string{
		{"role": "system", "content": instruction},
		{"role": "user", "content": text},
	}
	body := map[string]any{"model": c.chat.Model, "messages": messages, "max_tokens": 3072}
	resp, err := c.chat.post(body)
	if err != nil {
		return "", err
	}
	var result struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(resp, &result); err != nil {
		return "", fmt.Errorf("parse chat response: %w", err)
	}
	if len(result.Choices) == 0 {
		return "", fmt.Errorf("no choices")
	}
	return result.Choices[0].Message.Content, nil
}

// SummarizeJSON is like Summarize but adds response_format: json_object
// to enforce valid JSON output from the model. Only use when the instruction
// asks for JSON output (e.g. L2 summaries), not for natural language responses.
func (c *Client) SummarizeJSON(text, instruction string) (string, error) {
	if c == nil || c.chat == nil {
		return "", fmt.Errorf("AI not configured")
	}
	messages := []map[string]string{
		{"role": "system", "content": instruction},
		{"role": "user", "content": text},
	}
	body := map[string]any{
		"model":           c.chat.Model,
		"messages":        messages,
		"max_tokens":      3072,
		"response_format": map[string]string{"type": "json_object"},
	}
	resp, err := c.chat.post(body)
	if err != nil {
		return "", err
	}
	var result struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(resp, &result); err != nil {
		return "", fmt.Errorf("parse chat response: %w", err)
	}
	if len(result.Choices) == 0 {
		return "", fmt.Errorf("no choices")
	}
	return result.Choices[0].Message.Content, nil
}

// RankSimilarity embeds query and candidates, then ranks by cosine similarity.
func (c *Client) RankSimilarity(query string, candidates []string) ([]RankedResult, error) {
	texts := make([]string, 1+len(candidates))
	texts[0] = query
	copy(texts[1:], candidates)
	embs, err := c.Embed(texts)
	if err != nil {
		return nil, err
	}
	if len(embs) != len(texts) {
		return nil, fmt.Errorf("embedding count mismatch: got %d, want %d", len(embs), len(texts))
	}
	queryEmb := embs[0]
	candEmbs := embs[1:]
	results := make([]RankedResult, len(candidates))
	for i, emb := range candEmbs {
		results[i] = RankedResult{Text: candidates[i], Score: CosineSimilarity(queryEmb, emb), Index: i}
	}
	return results, nil
}

// ── Chat (agent loop support) ──────────────────────────────────────────

// ChatMessage is a single message in a chat conversation.
type ChatMessage struct {
	Role       string        `json:"role"`
	Content    string        `json:"content,omitempty"`
	ToolCalls  []ToolCallMsg `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	Name       string        `json:"name,omitempty"`
}

// ToolCallMsg represents a tool call inside an assistant message.
type ToolCallMsg struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"` // "function"
	Function ToolCallFunction `json:"function"`
}

// ToolCallFunction holds the name and JSON-encoded arguments.
type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolDef describes a tool available to the model.
type ToolDef struct {
	Type     string          `json:"type"` // "function"
	Function ToolDefFunction `json:"function"`
}

// ToolDefFunction is the function-level definition.
type ToolDefFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// ToolCall is a parsed tool call returned from Chat().
type ToolCall struct {
	ID   string
	Name string
	Args map[string]any
}

// ChatResponse is the decoded result of a chat completion.
type ChatResponse struct {
	Content   string
	ToolCalls []ToolCall
}

// Chat sends messages to the /chat/completions endpoint with optional tool definitions.
func (c *Client) Chat(messages []ChatMessage, tools []ToolDef) (*ChatResponse, error) {
	if c == nil || c.chat == nil {
		return nil, fmt.Errorf("AI not configured: set ai_endpoint in .pmai/config.json")
	}

	body := map[string]any{
		"model":    c.chat.Model,
		"messages": messages,
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}

	resp, err := c.chat.post(body)
	if err != nil {
		return nil, err
	}

	var result struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(resp, &result); err != nil {
		return nil, fmt.Errorf("parse chat response: %w", err)
	}
	if len(result.Choices) == 0 {
		return nil, fmt.Errorf("no choices in response")
	}

	msg := result.Choices[0].Message
	out := &ChatResponse{
		Content: msg.Content,
	}

	for _, tc := range msg.ToolCalls {
		var args map[string]any
		if tc.Function.Arguments != "" {
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
				args = map[string]any{"_raw": tc.Function.Arguments}
			}
		}
		if args == nil {
			args = map[string]any{}
		}
		out.ToolCalls = append(out.ToolCalls, ToolCall{
			ID:   tc.ID,
			Name: tc.Function.Name,
			Args: args,
		})
	}

	return out, nil
}

// post sends a JSON POST request to the resolved endpoint and returns the raw body.
func (b *Backend) post(body any) ([]byte, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	req, err := http.NewRequest(http.MethodPost, b.Endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	for k, v := range b.Headers {
		if strings.TrimSpace(k) != "" {
			req.Header.Set(k, v)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	if b.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+b.APIKey)
	}
	resp, err := b.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http post %s: %w", b.Endpoint, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d from %s: %s", resp.StatusCode, b.Endpoint, string(data))
	}
	return data, nil
}
