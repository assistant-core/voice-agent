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
	// replies, before that.
	ttsMaxAge = 540 * time.Second
	// Longest silence from the service while it owes us audio.
	ttsStallTimeout = 10 * time.Second
	ttsClearTimeout = 2 * time.Second
)

// TTS speaks replies as 24 kHz mono PCM16. Text goes in while it is still being
// written, and one connection stays open across replies.
type TTS struct {
	client          Client
	language, voice string

	mu   sync.Mutex
	conn *ttsConn
}

// TextPart is the next bit of a reply. End closes the sentence it belongs to.
type TextPart struct {
	Text string
	End  bool
}

// NewTTS does not connect; Warm or the first Stream does.
func (c Client) NewTTS(language, voice string) *TTS {
	return &TTS{client: c, language: language, voice: voice}
}

// Warm connects ahead of the next Stream, so that it skips the handshake.
func (t *TTS) Warm(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ensure(ctx)
}

// Stream speaks the parts until the channel closes. Synthesis starts before a
// sentence is complete, but onAudio gets its audio, as whole samples, only once
// it is: then the caller knows what is being said. sentence counts from 0.
// Canceling ctx stops the synthesis and keeps the connection.
func (t *TTS) Stream(ctx context.Context, parts <-chan TextPart, onAudio func(sentence int, pcm []byte) error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	var sent []TextPart
	for attempt := 0; ; attempt++ {
		if err := t.ensure(ctx); err != nil {
			return err
		}
		heard := false
		err := t.conn.stream(ctx, &sent, parts, func(sentence int, pcm []byte) error {
			heard = true
			return onAudio(sentence, pcm)
		})
		if err == nil || ctx.Err() != nil {
			return err
		}
		t.drop()
		// A connection that died while idle shows up here. Say it again on a
		// new one, once, unless part of it has already been heard.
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
		// text_normalization stays off: it adds about 200 ms, and the voice
		// reads numbers, dates and prices well without it. The levels of
		// optimize_streaming_latency made no measurable difference.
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

// stream sends what is in sent, then parts, which it adds to sent. Sentences go
// out as consecutive utterances without waiting for each other's audio, so
// there is no gap between them.
func (c *ttsConn) stream(ctx context.Context, sent *[]TextPart, parts <-chan TextPart, onAudio func(int, []byte) error) error {
	ended, spoken := 0, 0 // sentences sent in full, and with all audio received
	open := false         // text of an unfinished sentence was sent
	var odd []byte        // first byte of a sample split across chunks
	var held []byte       // audio of a sentence whose text is not complete yet
	deliver := func() error {
		if spoken >= ended || len(held) == 0 {
			return nil
		}
		pcm := held
		held = nil
		return onAudio(spoken, pcm)
	}
	send := func(part TextPart) error {
		if part.Text != "" {
			if err := c.writeJSON(map[string]string{"type": "text.delta", "delta": part.Text}); err != nil {
				return err
			}
			open = true
		}
		if !part.End {
			return nil
		}
		ended++
		open = false
		if err := c.writeJSON(map[string]string{"type": "text.done"}); err != nil {
			return err
		}
		return deliver()
	}
	for _, part := range *sent {
		if err := send(part); err != nil {
			return err
		}
	}

	stall := time.NewTimer(ttsStallTimeout)
	defer stall.Stop()
	for parts != nil || spoken < ended {
		select {
		case part, ok := <-parts:
			if !ok {
				parts = nil
				continue
			}
			*sent = append(*sent, part)
			stall.Reset(ttsStallTimeout)
			if err := send(part); err != nil {
				return c.stop(err)
			}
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
				spoken++
				odd, held = nil, nil
			case "audio.delta":
				chunk, err := base64.StdEncoding.DecodeString(event.Delta)
				if err != nil {
					return fmt.Errorf("xai tts: %w", err)
				}
				chunk = append(odd, chunk...)
				whole := len(chunk) &^ 1
				odd = append([]byte(nil), chunk[whole:]...)
				held = append(held, chunk[:whole]...)
				if err := deliver(); err != nil {
					return c.stop(err)
				}
			}
		case <-stall.C:
			if spoken < ended {
				return errors.New("xai tts: no audio")
			}
			stall.Reset(ttsStallTimeout) // Waiting for text, not for audio.
		case <-ctx.Done():
			return c.stop(ctx.Err())
		}
	}
	if open {
		// The text broke off. Do not let the rest start the next reply.
		c.interrupt()
	}
	return nil
}

func (c *ttsConn) writeJSON(message map[string]string) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if err := write(c.ctx, c.conn, websocket.MessageText, data); err != nil {
		return fmt.Errorf("xai tts: %w", err)
	}
	return nil
}

// stop drops the speech in progress and returns err.
func (c *ttsConn) stop(err error) error {
	c.interrupt()
	return err
}

// interrupt cancels everything sent so far, queued sentences included: the
// service confirms with one audio.clear after the last of it.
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
