package xai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	// xAI ends a speech session after 600 seconds, so it is replaced, between
	// sentences, before that.
	ttsMaxAge = 540 * time.Second
	// Longest silence from the service while it owes us audio.
	ttsStallTimeout = 10 * time.Second
	ttsClearTimeout = 2 * time.Second
)

// TTS speaks sentences one at a time as 24 kHz mono PCM16. It keeps one
// connection open across sentences and replaces it when needed.
type TTS struct {
	client          Client
	language, voice string

	mu   sync.Mutex
	conn *ttsConn
}

// NewTTS does not connect; Warm or the first Speak does.
func (c Client) NewTTS(language, voice string) *TTS {
	return &TTS{client: c, language: language, voice: voice}
}

// Warm connects ahead of the next Speak, so that it skips the handshake.
func (t *TTS) Warm(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ensure(ctx)
}

// Speak synthesizes text and hands over whole samples as they arrive.
// Canceling ctx stops the synthesis and keeps the connection.
func (t *TTS) Speak(ctx context.Context, text string, onAudio func([]byte) error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for attempt := 0; ; attempt++ {
		if err := t.ensure(ctx); err != nil {
			return err
		}
		heard := false
		err := t.conn.speak(ctx, text, func(pcm []byte) error {
			heard = true
			return onAudio(pcm)
		})
		if err == nil || ctx.Err() != nil {
			return err
		}
		t.drop()
		// A connection that died while idle shows up here. Try once more,
		// unless part of the sentence has already been heard.
		if heard || attempt > 0 {
			return err
		}
	}
}

// Close drops the connection.
func (t *TTS) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.drop()
}

func (t *TTS) ensure(ctx context.Context) error {
	if t.conn != nil && t.conn.usable(ctx) {
		return nil
	}
	t.drop()
	conn, err := t.client.dial(ctx, "/tts", url.Values{
		"voice":       {t.voice},
		"language":    {t.language},
		"codec":       {"pcm"},
		"sample_rate": {"24000"},
		// Smaller first chunk, so speech starts sooner.
		"optimize_streaming_latency": {"1"},
		// Read numbers and symbols as words.
		"text_normalization": {"true"},
	})
	if err != nil {
		return err
	}
	t.conn = newTTSConn(conn)
	return nil
}

func (t *TTS) drop() {
	if t.conn != nil {
		t.conn.close()
		t.conn = nil
	}
}

// ttsConn is one connection. A goroutine reads it for its whole life: the
// WebSocket library closes a connection when a pending read is canceled, and
// an interrupted sentence must not cost a new handshake.
type ttsConn struct {
	conn     *websocket.Conn
	events   chan ttsEvent
	ctx      context.Context
	cancel   context.CancelFunc
	opened   time.Time
	clearing bool
}

type ttsEvent struct {
	Type    string `json:"type"`
	Delta   string `json:"delta"`
	Message string `json:"message"`
	err     error
}

func newTTSConn(conn *websocket.Conn) *ttsConn {
	ctx, cancel := context.WithCancel(context.Background())
	c := &ttsConn{conn: conn, events: make(chan ttsEvent, 64), ctx: ctx, cancel: cancel, opened: time.Now()}
	go c.readLoop()
	return c
}

func (c *ttsConn) readLoop() {
	defer close(c.events)
	for {
		var event ttsEvent
		_, data, err := c.conn.Read(c.ctx)
		if err == nil {
			err = json.Unmarshal(data, &event)
		}
		if err == nil && event.Type == "error" {
			err = errors.New(event.Message)
		}
		event.err = err
		select {
		case c.events <- event:
		case <-c.ctx.Done():
			return
		}
		if err != nil {
			return
		}
	}
}

// usable reports whether the next sentence can go out on this connection.
func (c *ttsConn) usable(ctx context.Context) bool {
	if time.Since(c.opened) > ttsMaxAge {
		return false
	}
	if c.clearing {
		return c.awaitClear(ctx)
	}
	select {
	case <-c.events: // Closed or failed while idle: nothing else is sent unasked.
		return false
	default:
		return true
	}
}

// awaitClear skips what is left of an interrupted sentence.
func (c *ttsConn) awaitClear(ctx context.Context) bool {
	timeout := time.NewTimer(ttsClearTimeout)
	defer timeout.Stop()
	for {
		select {
		case event, ok := <-c.events:
			if !ok || event.err != nil {
				return false
			}
			if event.Type == "audio.clear" {
				c.clearing = false
				return true
			}
		case <-timeout.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

func (c *ttsConn) speak(ctx context.Context, text string, onAudio func([]byte) error) error {
	for _, message := range []any{
		map[string]string{"type": "text.delta", "delta": text},
		map[string]string{"type": "text.done"},
	} {
		data, err := json.Marshal(message)
		if err != nil {
			return err
		}
		if err := write(c.ctx, c.conn, websocket.MessageText, data); err != nil {
			return fmt.Errorf("xai tts: %w", err)
		}
	}
	// Chunks may split a 16-bit sample; its first byte waits for the next one.
	var odd []byte
	stall := time.NewTimer(ttsStallTimeout)
	defer stall.Stop()
	for {
		select {
		case event, ok := <-c.events:
			if !ok {
				return errors.New("xai tts: connection closed")
			}
			if event.err != nil {
				return fmt.Errorf("xai tts: %w", event.err)
			}
			stall.Reset(ttsStallTimeout)
			switch event.Type {
			case "audio.done":
				return nil
			case "audio.delta":
				chunk, err := base64.StdEncoding.DecodeString(event.Delta)
				if err != nil {
					return fmt.Errorf("xai tts: %w", err)
				}
				pcm := append(odd, chunk...)
				whole := len(pcm) &^ 1
				odd = append([]byte(nil), pcm[whole:]...)
				if whole == 0 {
					continue
				}
				if err := onAudio(pcm[:whole]); err != nil {
					c.interrupt()
					return err
				}
			}
		case <-stall.C:
			return errors.New("xai tts: no audio")
		case <-ctx.Done():
			c.interrupt()
			return ctx.Err()
		}
	}
}

func (c *ttsConn) interrupt() {
	c.clearing = true
	if err := write(c.ctx, c.conn, websocket.MessageText, []byte(`{"type":"text.clear"}`)); err != nil {
		c.close()
	}
}

func (c *ttsConn) close() {
	c.cancel()
	c.conn.CloseNow()
}
