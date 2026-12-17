// Package xai talks to xAI's streaming speech-to-text and text-to-speech
// WebSockets.
//
// Docs: https://docs.x.ai/developers/model-capabilities/audio/voice
package xai

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/coder/websocket"
)

// DefaultURL is the production endpoint.
const DefaultURL = "wss://api.x.ai/v1"

const (
	dialTimeout  = 10 * time.Second
	writeTimeout = 5 * time.Second
	// Audio arrives as base64 inside JSON, well past the library's 32 KiB default.
	readLimit = 8 << 20
)

// Client holds the credentials shared by both services.
type Client struct {
	APIKey string
	// URL is DefaultURL unless a test points it at a fake.
	URL string
}

func (c Client) dial(ctx context.Context, path string, query url.Values) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	conn, response, err := websocket.Dial(ctx, c.URL+path+"?"+query.Encode(), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + c.APIKey}},
	})
	if err != nil {
		if response != nil {
			// The library keeps the start of the body, which says what is wrong.
			reason, _ := io.ReadAll(io.LimitReader(response.Body, 300))
			return nil, fmt.Errorf("xai %s: status %d: %s", path, response.StatusCode, bytes.TrimSpace(reason))
		}
		return nil, fmt.Errorf("xai %s: %w", path, err)
	}
	conn.SetReadLimit(readLimit)
	return conn, nil
}

func write(ctx context.Context, conn *websocket.Conn, kind websocket.MessageType, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return conn.Write(ctx, kind, data)
}
