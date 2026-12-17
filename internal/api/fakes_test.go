package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/assistant-core/character-server/internal/deepseek"
)

// upstream plays xAI and DeepSeek.
type upstream struct {
	*httptest.Server

	mu sync.Mutex
	// transcripts answer finalize requests in order; "" answers with no words
	// and a missing one does not answer.
	transcripts []string
	// hold delays each transcript until it is closed.
	hold chan struct{}
	// reply is the model's text, sent in pieces.
	reply []string
	// replyStatus overrides 200.
	replyStatus int
	// audio is how much speech each sentence yields.
	audio time.Duration
	// endless sentences never finish by themselves.
	endless bool

	prompts  [][]deepseek.Message
	thinking []string
	spoken   []string
	clears   int
	sttCount int
	dropSTT  bool // close the first recognition stream right away
}

func newUpstream(t *testing.T) *upstream {
	u := &upstream{reply: []string{"😆 Chào bạn nhé! ", "Mình khỏe lắm."}, audio: 20 * time.Millisecond}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /stt", u.serveSTT)
	mux.HandleFunc("GET /tts", u.serveTTS)
	mux.HandleFunc("POST /chat/completions", u.serveChat)
	u.Server = httptest.NewServer(mux)
	t.Cleanup(u.CloseClientConnections)
	return u
}

func (u *upstream) set(change func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	change()
}

func (u *upstream) serveSTT(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := context.Background()
	send := func(event map[string]any) {
		data, _ := json.Marshal(event)
		_ = conn.Write(ctx, websocket.MessageText, data)
	}
	u.mu.Lock()
	u.sttCount++
	drop := u.dropSTT && u.sttCount == 1
	u.mu.Unlock()
	send(map[string]any{"type": "transcript.created"})
	if drop {
		return
	}
	samples := 0
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if kind == websocket.MessageBinary {
			samples += len(data) / 2
			continue
		}
		u.mu.Lock()
		hold := u.hold
		answer := len(u.transcripts) > 0
		var text string
		if answer {
			text, u.transcripts = u.transcripts[0], u.transcripts[1:]
		}
		u.mu.Unlock()
		if !answer {
			continue
		}
		end := float64(samples) / 16000
		go func() {
			if hold != nil {
				<-hold
			}
			words := []map[string]any{}
			if text != "" {
				words = append(words, map[string]any{"text": text, "start": end - 0.7, "end": end - 0.5})
			}
			send(map[string]any{
				"type": "transcript.partial", "text": text, "words": words,
				"is_final": true, "speech_final": true, "start": 0, "duration": end - 0.5,
			})
		}()
	}
}

func (u *upstream) serveTTS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := context.Background()
	text := ""
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var message struct{ Type, Delta string }
		_ = json.Unmarshal(data, &message)
		switch message.Type {
		case "text.delta":
			text += message.Delta
		case "text.clear":
			u.set(func() { u.clears++ })
			_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"audio.clear"}`))
		case "text.done":
			u.mu.Lock()
			u.spoken = append(u.spoken, text)
			audio, endless := u.audio, u.endless
			u.mu.Unlock()
			text = ""
			pcm := make([]byte, 2*int(audio.Seconds()*24000))
			// Odd chunk sizes split a sample across messages.
			for len(pcm) > 0 {
				n := min(len(pcm), 4801)
				_ = conn.Write(ctx, websocket.MessageText, fmt.Appendf(nil,
					`{"type":"audio.delta","delta":%q}`, base64.StdEncoding.EncodeToString(pcm[:n])))
				pcm = pcm[n:]
			}
			if !endless {
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"audio.done"}`))
			}
		}
	}
}

func (u *upstream) serveChat(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Messages []deepseek.Message
		Thinking struct{ Type string }
	}
	body, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(body, &request)
	u.mu.Lock()
	u.prompts = append(u.prompts, request.Messages)
	u.thinking = append(u.thinking, request.Thinking.Type)
	reply, status := u.reply, u.replyStatus
	u.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	fmt.Fprint(w, ": keep-alive\n\n")
	for _, piece := range reply {
		data, _ := json.Marshal(piece)
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\n", data)
		w.(http.Flusher).Flush()
	}
	fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
}
