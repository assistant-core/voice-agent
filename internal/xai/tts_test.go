package xai

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeTTS answers each text.done with one chunk and audio.done. It returns
// how many connections were opened.
func fakeTTS(t *testing.T, serve func(connection int, message string, send func(string)) bool) (Client, *atomic.Int32) {
	var opened atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		connection := int(opened.Add(1))
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			if !serve(connection, string(data), func(event string) {
				_ = conn.Write(context.Background(), websocket.MessageText, []byte(event))
			}) {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	return Client{URL: strings.Replace(server.URL, "http", "ws", 1)}, &opened
}

func speakOnce(tts *TTS) (string, error) {
	var audio []byte
	err := tts.Speak(context.Background(), "Chào", func(pcm []byte) error {
		audio = append(audio, pcm...)
		return nil
	})
	return string(audio), err
}

func TestSpeakReusesAndReplacesTheConnection(t *testing.T) {
	client, opened := fakeTTS(t, func(_ int, message string, send func(string)) bool {
		if strings.Contains(message, "text.done") {
			send(`{"type":"audio.delta","delta":"YWJj"}`) // abc
			send(`{"type":"audio.delta","delta":"ZA=="}`) // d
			send(`{"type":"audio.done"}`)
		}
		return true
	})
	tts := client.NewTTS("vi", "eve")
	defer tts.Close()
	for range 2 {
		if got, err := speakOnce(tts); got != "abcd" || err != nil {
			t.Fatalf("got %q, %v", got, err)
		}
	}
	if opened.Load() != 1 {
		t.Errorf("%d connections for two sentences", opened.Load())
	}
	// xAI ends old sessions, so they are replaced first.
	tts.conn.opened = time.Now().Add(-ttsMaxAge - time.Second)
	if _, err := speakOnce(tts); err != nil || opened.Load() != 2 {
		t.Errorf("%v, %d connections", err, opened.Load())
	}
}

func TestSpeakRetriesOnlyBeforeAudio(t *testing.T) {
	for name, partial := range map[string]bool{"dead connection": false, "lost halfway": true} {
		client, opened := fakeTTS(t, func(connection int, message string, send func(string)) bool {
			if !strings.Contains(message, "text.done") {
				return true
			}
			if connection == 1 {
				if partial {
					send(`{"type":"audio.delta","delta":"YWI="}`)
				}
				return false
			}
			send(`{"type":"audio.done"}`)
			return true
		})
		tts := client.NewTTS("vi", "eve")
		_, err := speakOnce(tts)
		if (err != nil) != partial {
			t.Errorf("%s: error %v after %d connections", name, err, opened.Load())
		}
		tts.Close()
	}
}

func TestInterruptKeepsTheConnection(t *testing.T) {
	client, opened := fakeTTS(t, func(_ int, message string, send func(string)) bool {
		switch {
		case strings.Contains(message, "endless"):
			send(`{"type":"audio.delta","delta":"b2xk"}`) // old
		case strings.Contains(message, "text.clear"):
			send(`{"type":"audio.delta","delta":"b2xk"}`) // already on its way
			send(`{"type":"audio.clear"}`)
		case strings.Contains(message, "Chào"):
			send(`{"type":"audio.delta","delta":"bmV3IQ=="}`) // new!
			send(`{"type":"audio.done"}`)
		}
		return true
	})
	tts := client.NewTTS("vi", "eve")
	defer tts.Close()
	ctx, cancel := context.WithCancel(context.Background())
	err := tts.Speak(ctx, "endless", func([]byte) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if got, err := speakOnce(tts); got != "new!" || err != nil || opened.Load() != 1 {
		t.Errorf("got %q, %v after %d connections", got, err, opened.Load())
	}
}
