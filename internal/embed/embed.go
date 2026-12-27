// Package embed talks to an OpenAI-compatible embeddings endpoint. For
// OpenRouter every request is pinned to ZDR endpoints: notes are personal and
// this is the only place they leave the server.
package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

type Client struct {
	url   string
	key   string
	model string
	dim   int
	hc    *http.Client
}

func New(url, key, model string, dim int) *Client {
	return &Client{
		url:   url,
		key:   key,
		model: model,
		dim:   dim,
		hc:    &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *Client) Model() string { return c.model }
func (c *Client) Dim() int      { return c.dim }

type request struct {
	Model    string   `json:"model"`
	Input    []string `json:"input"`
	Provider struct {
		ZDR            bool   `json:"zdr"`
		DataCollection string `json:"data_collection"`
	} `json:"provider"`
}

type response struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Usage struct {
		TotalTokens int `json:"total_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (c *Client) Embed(ctx context.Context, texts []string) ([][]float32, int, error) {
	if len(texts) == 0 {
		return nil, 0, nil
	}
	body := request{Model: c.model, Input: texts}
	body.Provider.ZDR = true
	body.Provider.DataCollection = "deny"
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(raw))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, 0, err
	}
	var r response
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, 0, fmt.Errorf("embeddings: %s: %s", resp.Status, truncate(data, 300))
	}
	if r.Error != nil {
		return nil, 0, fmt.Errorf("embeddings: %s", r.Error.Message)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("embeddings: %s: %s", resp.Status, truncate(data, 300))
	}
	if len(r.Data) != len(texts) {
		return nil, 0, fmt.Errorf("embeddings: got %d vectors for %d texts", len(r.Data), len(texts))
	}
	out := make([][]float32, len(texts))
	for _, d := range r.Data {
		if d.Index < 0 || d.Index >= len(out) {
			return nil, 0, fmt.Errorf("embeddings: bad index %d", d.Index)
		}
		if c.dim > 0 && len(d.Embedding) != c.dim {
			return nil, 0, fmt.Errorf("embeddings: dim %d, expected %d", len(d.Embedding), c.dim)
		}
		out[d.Index] = d.Embedding
	}
	return out, r.Usage.TotalTokens, nil
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "…"
}
