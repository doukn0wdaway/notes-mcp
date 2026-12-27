// Package garden distills raw dumps into structured records through an
// OpenAI-compatible chat endpoint. It is deliberately outside the MCP write
// path: the model only proposes JSON actions, and the store validates them.
package garden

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

const (
	DefaultURL   = "https://opencode.ai/inference/go/openai/v1/chat/completions"
	DefaultModel = "deepseek-v4.1-flash"
)

type Client struct {
	url   string
	key   string
	model string
	hc    *http.Client
}

func NewClient(url, key, model string) *Client {
	if strings.TrimSpace(url) == "" {
		url = DefaultURL
	}
	if strings.TrimSpace(model) == "" {
		model = DefaultModel
	}
	url = strings.TrimRight(url, "/")
	if !strings.HasSuffix(url, "/chat/completions") {
		url += "/chat/completions"
	}
	return &Client{
		url:   url,
		key:   strings.TrimSpace(key),
		model: strings.TrimSpace(model),
		hc:    &http.Client{Timeout: 90 * time.Second},
	}
}

func (c *Client) Model() string { return c.model }
func (c *Client) URL() string   { return c.url }

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model          string    `json:"model"`
	Messages       []message `json:"messages"`
	MaxTokens      int       `json:"max_tokens,omitempty"`
	ResponseFormat *struct {
		Type string `json:"type"`
	} `json:"response_format,omitempty"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// Chat sends one non-streaming completion request. Transport and non-2xx
// failures are returned as errors; the caller leaves the capture in the inbox.
func (c *Client) Chat(ctx context.Context, system, user string) (string, Usage, error) {
	reqBody := chatRequest{
		Model: c.model,
		Messages: []message{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
		MaxTokens: 8192,
		ResponseFormat: &struct {
			Type string `json:"type"`
		}{Type: "json_object"},
	}
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return "", Usage{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(raw))
	if err != nil {
		return "", Usage{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "notes-gardener/0.1")
	// OpenCode Go uses this header for routing / cache locality. One constant
	// id keeps every gardener request on the same session.
	req.Header.Set("x-opencode-session", "notes-gardener")

	resp, err := c.hc.Do(req)
	if err != nil {
		return "", Usage{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", Usage{}, err
	}
	var r chatResponse
	if err := json.Unmarshal(data, &r); err != nil {
		return "", Usage{}, fmt.Errorf("garden: %s: %s", resp.Status, truncate(data, 300))
	}
	if r.Error != nil && r.Error.Message != "" {
		return "", Usage{}, fmt.Errorf("garden: %s: %s", resp.Status, r.Error.Message)
	}
	if resp.StatusCode != http.StatusOK {
		return "", Usage{}, fmt.Errorf("garden: %s: %s", resp.Status, truncate(data, 300))
	}
	if len(r.Choices) == 0 {
		return "", Usage{}, fmt.Errorf("garden: response has no choices")
	}
	content := strings.TrimSpace(r.Choices[0].Message.Content)
	if content == "" {
		return "", Usage{}, fmt.Errorf("garden: empty response content")
	}
	u := Usage{
		PromptTokens:     r.Usage.PromptTokens,
		CompletionTokens: r.Usage.CompletionTokens,
		TotalTokens:      r.Usage.TotalTokens,
	}
	return content, u, nil
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "…"
}
