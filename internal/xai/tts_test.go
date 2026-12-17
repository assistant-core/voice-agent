package xai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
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

func say(parts ...TextPart) <-chan TextPart {
	c := make(chan TextPart, len(parts))
	for _, part := range parts {
		c <- part
	}
	close(c)
	return c
}

func speakOnce(tts *TTS) (string, error) {
	var audio []byte
	err := tts.Stream(context.Background(), say(TextPart{Text: "Chào", End: true}), func(_ int, pcm []byte) error {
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
	err := tts.Stream(ctx, say(TextPart{Text: "endless", End: true}), func(int, []byte) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if got, err := speakOnce(tts); got != "new!" || err != nil || opened.Load() != 1 {
		t.Errorf("got %q, %v after %d connections", got, err, opened.Load())
	}
}

func TestStreamText(t *testing.T) {
	var log []string
	var mu sync.Mutex
	client, _ := fakeTTS(t, func(_ int, message string, send func(string)) bool {
		mu.Lock()
		defer mu.Unlock()
		log = append(log, message)
		switch {
		case strings.Contains(message, `"Xin "`): // Audio before the text is complete.
			send(`{"type":"audio.delta","delta":"YWI="}`) // ab
		case strings.Contains(message, "text.done"):
			send(`{"type":"audio.delta","delta":"Y2Q="}`) // cd
			send(`{"type":"audio.done"}`)
		case strings.Contains(message, "text.clear"):
			send(`{"type":"audio.clear"}`)
		}
		return true
	})
	tts := client.NewTTS("vi", "eve")
	defer tts.Close()

	parts := make(chan TextPart)
	got := make(chan string, 8)
	finished := make(chan error)
	go func() {
		finished <- tts.Stream(context.Background(), parts, func(sentence int, pcm []byte) error {
			got <- fmt.Sprint(sentence, string(pcm))
			return nil
		})
	}()
	parts <- TextPart{Text: "Xin "}
	select {
	case audio := <-got:
		t.Errorf("%q came before its sentence was complete", audio)
	case <-time.After(100 * time.Millisecond):
	}
	parts <- TextPart{Text: "chào.", End: true}
	parts <- TextPart{Text: "Mochi đây.", End: true} // Not waiting for audio.done.
	parts <- TextPart{Text: "Mình"}                  // The model breaks off here.
	close(parts)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	close(got)
	var audio []string
	for piece := range got {
		audio = append(audio, piece)
	}
	if want := []string{"0ab", "0cd", "1cd"}; !slices.Equal(audio, want) {
		t.Errorf("got %v, want %v", audio, want)
	}
	if text, err := speakOnce(tts); text != "cd" || err != nil {
		t.Errorf("next reply: %q, %v", text, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(log[len(log)-3], "text.clear") {
		t.Errorf("the broken sentence was not cleared: %v", log)
	}
}
