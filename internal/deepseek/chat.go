// Package deepseek streams replies from the DeepSeek chat API.
//
// Docs: https://api-docs.deepseek.com
package deepseek

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// DefaultURL is the production endpoint.
	DefaultURL = "https://api.deepseek.com"
	// Model is the fast chat model.
	Model = "deepseek-flash"
	// Spoken replies are short; this only stops a runaway one.
	maxTokens = 400
	// A connection used this recently is still open.
	warmFor = 30 * time.Second
)

// Message is one chat message; Role is system, user or assistant.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Client calls the chat API. It is safe for concurrent use.
type Client struct {
	apiKey, url string
	http        *http.Client
	used        atomic.Int64 // Unix time of the latest request
}

// New returns a client; url is DefaultURL unless a test points it at a fake.
func New(apiKey, url string) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 15 * time.Second
	transport.MaxIdleConnsPerHost = 32
	return &Client{apiKey: apiKey, url: url, http: &http.Client{Transport: transport}}
}

// Warm opens a connection if there may be none, so that the next Stream skips
// the handshake. It is best effort.
func (c *Client) Warm(ctx context.Context) {
	now := time.Now()
	if last := c.used.Swap(now.Unix()); now.Sub(time.Unix(last, 0)) < warmFor {
		return
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url+"/models", nil)
	if err != nil {
		return
	}
	request.Header.Set("Authorization", "Bearer "+c.apiKey)
	if response, err := c.http.Do(request); err == nil {
		// Reading to the end returns the connection to the pool.
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
		response.Body.Close()
	}
}

// Stream calls onText with each piece of the reply. truncated reports a reply
// that was cut at the length limit.
func (c *Client) Stream(ctx context.Context, messages []Message, onText func(string) error) (truncated bool, err error) {
	body, err := json.Marshal(map[string]any{
		"model":      Model,
		"messages":   messages,
		"stream":     true,
		"max_tokens": maxTokens,
		// On by default, and it would hold back the first word for seconds.
		"thinking": map[string]string{"type": "disabled"},
	})
	if err != nil {
		return false, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	request.Header.Set("Authorization", "Bearer "+c.apiKey)
	request.Header.Set("Content-Type", "application/json")
	c.used.Store(time.Now().Unix())
	response, err := c.http.Do(request)
	if err != nil {
		return false, fmt.Errorf("deepseek: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		if response.StatusCode == http.StatusUnauthorized {
			// Their explanation quotes the end of the key.
			return false, errors.New("deepseek: the API key is wrong")
		}
		reason, _ := io.ReadAll(io.LimitReader(response.Body, 300))
		return false, fmt.Errorf("deepseek: status %d: %s", response.StatusCode, bytes.TrimSpace(reason))
	}

	lines := bufio.NewScanner(response.Body)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		// Blank lines and ": keep-alive" comments carry no data.
		data, ok := strings.CutPrefix(lines.Text(), "data:")
		if !ok {
			continue
		}
		if data = strings.TrimSpace(data); data == "[DONE]" {
			return truncated, nil
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return false, fmt.Errorf("deepseek: %w", err)
		}
		for _, choice := range chunk.Choices {
			truncated = truncated || choice.FinishReason == "length"
			if choice.Delta.Content == "" {
				continue
			}
			if err := onText(choice.Delta.Content); err != nil {
				return false, err
			}
		}
	}
	if err := lines.Err(); err != nil {
		return false, fmt.Errorf("deepseek: %w", err)
	}
	return false, errors.New("deepseek: stream ended early")
}
