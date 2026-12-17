package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/assistant-core/character-server/internal/deepseek"
	"github.com/assistant-core/character-server/internal/voice"
	"github.com/assistant-core/character-server/internal/xai"
)

const apiKey = "secret"

type harness struct {
	t        *testing.T
	upstream *upstream
	engine   *voice.Engine
	url      string
	stop     context.CancelFunc
}

func newHarness(t *testing.T, change func(*voice.Engine, *Config)) *harness {
	t.Helper()
	u := newUpstream(t)
	engine := &voice.Engine{
		XAI:      xai.Client{APIKey: "x", URL: strings.Replace(u.URL, "http", "ws", 1)},
		Chat:     deepseek.New("d", u.URL),
		Voice:    "eve",
		Persona:  "You are Mochi.",
		Greeting: func(string) string { return "" },
		// Loud is speech: the tests send a constant level.
		NewVAD: func() (func([]float32) float32, error) {
			return func(frame []float32) float32 { return min(1, 4*frame[0]) }, nil
		},
		Limits: voice.DefaultLimits,
	}
	config := Config{APIKey: apiKey, AllowedOrigins: []string{"https://mochi.example"}, Language: "vi", MaxSessions: 2}
	if change != nil {
		change(engine, &config)
	}
	var handler http.Handler
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	config.PublicURL, _ = url.Parse(front.URL)
	lifetime, stop := context.WithCancel(context.Background())
	server := New(lifetime, config, engine)
	handler = server.Handler()
	t.Cleanup(func() {
		stop()
		server.Wait()
		front.Close()
	})
	return &harness{t: t, upstream: u, engine: engine, url: front.URL, stop: stop}
}

// body is what character-web's broker posts.
func body(change func(map[string]any)) map[string]any {
	b := map[string]any{
		"external_user_id": "character:1", "mode": "standard", "turn_detection": "server_vad",
		"max_session_seconds": 600, "emotion": true,
		"input_audio_format":  map[string]any{"codec": "pcm_s16le", "sample_rate_hz": 16000, "channels": 1},
		"output_audio_format": map[string]any{"codec": "pcm_s16le", "sample_rate_hz": 24000, "channels": 1},
	}
	if change != nil {
		change(b)
	}
	return b
}

func (h *harness) create(key string, b map[string]any) (int, map[string]string) {
	h.t.Helper()
	data, _ := json.Marshal(b)
	request, _ := http.NewRequest("POST", h.url+"/v1/voice/sessions", bytes.NewReader(data))
	request.Header.Set("Authorization", "Bearer "+key)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		h.t.Fatal(err)
	}
	defer response.Body.Close()
	var grant map[string]string
	_ = json.NewDecoder(response.Body).Decode(&grant)
	return response.StatusCode, grant
}

type client struct {
	t     *testing.T
	conn  *websocket.Conn
	seq   int
	audio int // bytes since the last event
	log   []string
}

func (h *harness) dial(origin string) *client {
	h.t.Helper()
	header := http.Header{}
	if origin != "" {
		header.Set("Origin", origin)
	}
	conn, _, err := websocket.Dial(context.Background(), strings.Replace(h.url, "http", "ws", 1)+"/v1/voice", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		h.t.Fatal(err)
	}
	conn.SetReadLimit(-1)
	h.t.Cleanup(func() { conn.CloseNow() })
	return &client{t: h.t, conn: conn}
}

// call opens a session and its audio input.
func (h *harness) call(change func(map[string]any), conversation string) *client {
	h.t.Helper()
	status, grant := h.create(apiKey, body(change))
	if status != http.StatusCreated {
		h.t.Fatalf("status %d: %v", status, grant)
	}
	c := h.dial("")
	start := map[string]any{"type": "session.start", "token": grant["token"]}
	if conversation != "" {
		start["conversation_id"] = conversation
	}
	c.send(start)
	c.until("session.created")
	c.send(map[string]any{"type": "input_audio.start"})
	return c
}

func (c *client) send(event map[string]any) {
	c.t.Helper()
	data, _ := json.Marshal(event)
	if err := c.conn.Write(context.Background(), websocket.MessageText, data); err != nil {
		c.t.Fatal(err)
	}
}

// speak sends audio in 40 ms frames, faster than real time.
func (c *client) speak(loud bool, length time.Duration) {
	c.t.Helper()
	frame := make([]byte, 1280)
	if loud {
		for i := 0; i < len(frame); i += 2 {
			binary.LittleEndian.PutUint16(frame[i:], 16000)
		}
	}
	for range int(length / (40 * time.Millisecond)) {
		if err := c.conn.Write(context.Background(), websocket.MessageBinary, frame); err != nil {
			c.t.Fatal(err)
		}
	}
}

// turn says something and stops.
func (c *client) turn() {
	c.speak(true, 800*time.Millisecond)
	c.speak(false, 800*time.Millisecond)
}

func (c *client) next() (map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		kind, data, err := c.conn.Read(ctx)
		if err != nil {
			return nil, err
		}
		if kind == websocket.MessageBinary {
			if len(data)%2 != 0 {
				c.t.Errorf("audio message splits a sample: %d bytes", len(data))
			}
			if c.audio == 0 {
				c.log = append(c.log, "audio")
			}
			c.audio += len(data)
			continue
		}
		c.audio = 0
		var event map[string]any
		if err := json.Unmarshal(data, &event); err != nil {
			c.t.Fatal(err)
		}
		c.seq++
		if event["sequence"] != float64(c.seq) {
			c.t.Errorf("sequence %v, want %d", event["sequence"], c.seq)
		}
		c.log = append(c.log, event["type"].(string))
		return event, nil
	}
}

func (c *client) until(kind string) map[string]any {
	c.t.Helper()
	for {
		event, err := c.next()
		if err != nil {
			c.t.Fatalf("waiting for %s: %v (got %v)", kind, err, c.log)
		}
		if event["type"] == kind {
			return event
		}
	}
}

// untilAudio reads up to the first audio message after the last event.
func (c *client) untilAudio() {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		kind, data, err := c.conn.Read(ctx)
		if err != nil {
			c.t.Fatal(err)
		}
		if kind == websocket.MessageBinary {
			return
		}
		var event map[string]any
		_ = json.Unmarshal(data, &event)
		c.seq++
		c.log = append(c.log, event["type"].(string))
	}
}

func (c *client) closed() (websocket.StatusCode, string) {
	c.t.Helper()
	code := ""
	for {
		event, err := c.next()
		if err != nil {
			return websocket.CloseStatus(err), code
		}
		if event["type"] == "error" {
			code = event["error"].(map[string]any)["code"].(string)
		}
	}
}

func errorCode(event map[string]any) string {
	return event["error"].(map[string]any)["code"].(string)
}

func TestCreateSession(t *testing.T) {
	h := newHarness(t, nil)
	status, grant := h.create(apiKey, body(nil))
	if status != http.StatusCreated || grant["token"] == "" || grant["websocket_url"] != strings.Replace(h.url, "http", "ws", 1)+"/v1/voice" {
		t.Errorf("status %d, grant %v", status, grant)
	}
	if status, _ := h.create("wrong", body(nil)); status != http.StatusUnauthorized {
		t.Errorf("wrong key: status %d", status)
	}
	for name, change := range map[string]func(map[string]any){
		"realtime":    func(b map[string]any) { b["mode"] = "realtime" },
		"manual":      func(b map[string]any) { b["turn_detection"] = "manual" },
		"no user":     func(b map[string]any) { delete(b, "external_user_id") },
		"no format":   func(b map[string]any) { delete(b, "input_audio_format") },
		"opus":        func(b map[string]any) { b["output_audio_format"].(map[string]any)["codec"] = "opus" },
		"language":    func(b map[string]any) { b["language"] = "fr" },
		"max seconds": func(b map[string]any) { b["max_session_seconds"] = 5 },
	} {
		if status, problem := h.create(apiKey, body(change)); status != http.StatusUnprocessableEntity || problem["code"] != "VALIDATION_ERROR" {
			t.Errorf("%s: status %d, %v", name, status, problem)
		}
	}
	if status, _ := h.create(apiKey, body(func(b map[string]any) { b["conversation_id"] = "conv_x" })); status != http.StatusNotFound {
		t.Errorf("unknown conversation: status %d", status)
	}
}

func TestTurn(t *testing.T) {
	h := newHarness(t, nil)
	h.upstream.transcripts = []string{"Bạn khỏe không?"}
	c := h.call(func(b map[string]any) { b["include_metrics"] = true }, "")
	c.turn()
	if got := c.until("transcript.completed")["transcript"]; got != "Bạn khỏe không?" {
		t.Errorf("transcript %q", got)
	}
	if got := c.until("response.emotion"); got["emotion"] != "laughing" || got["emoji"] != "😆" {
		t.Errorf("emotion %v", got)
	}
	if got := c.until("output_audio.sentence_start"); got["text"] != "Chào bạn nhé!" || got["display_text"] != "😆 Chào bạn nhé!" {
		t.Errorf("first sentence %v", got)
	}
	completed := c.until("response.completed")
	if completed["status"] != "completed" || completed["message_id"] == nil || completed["text"] != "😆 Chào bạn nhé! Mình khỏe lắm." {
		t.Errorf("completed %v", completed)
	}
	metrics := c.until("response.metrics")
	for _, name := range []string{"end_of_utterance_ms", "transcription_ms", "llm_ttft_ms", "tts_ttfb_ms", "e2e_latency_ms"} {
		if _, ok := metrics[name]; !ok {
			t.Errorf("metrics miss %s: %v", name, metrics)
		}
	}
	c.log = slices.DeleteFunc(c.log, func(kind string) bool { return kind == "response.text.delta" })
	want := []string{
		"session.created", "conversation.created",
		"input_audio.speech_started", "input_audio.speech_stopped", "response.created",
		"transcript.completed", "response.emotion",
		"output_audio.started", "output_audio.sentence_start", "audio", "output_audio.sentence_start", "audio",
		"output_audio.stopped", "response.completed", "response.metrics",
	}
	if !slices.Equal(c.log, want) {
		t.Errorf("events\n got %v\nwant %v", c.log, want)
	}
	h.upstream.set(func() {
		if h.upstream.thinking[0] != "disabled" {
			t.Errorf("thinking is %q", h.upstream.thinking[0])
		}
	})
}

func TestGreetingThenBargeIn(t *testing.T) {
	h := newHarness(t, func(e *voice.Engine, _ *Config) {
		e.Greeting = func(string) string { return "🙂 Chào bạn, mình là Mochi!" }
	})
	h.upstream.set(func() {
		h.upstream.audio, h.upstream.endless = 10*time.Second, true
		h.upstream.transcripts = []string{"Dừng lại đi"}
	})
	c := h.call(nil, "")
	c.untilAudio()
	h.upstream.set(func() { h.upstream.audio, h.upstream.endless = 20*time.Millisecond, false })

	// Too short to interrupt.
	c.speak(true, 200*time.Millisecond)
	c.speak(false, 200*time.Millisecond)
	// Long enough.
	c.log = nil
	c.turn()
	if status := c.until("response.completed")["status"]; status != "cancelled" {
		t.Errorf("status %v", status)
	}
	c.until("input_audio.speech_started")
	if got := c.log[len(c.log)-3:]; !slices.Equal(got, []string{"output_audio.stopped", "response.completed", "input_audio.speech_started"}) {
		t.Errorf("barge-in order %v", got)
	}
	if status := c.until("response.completed")["status"]; status != "completed" {
		t.Errorf("next reply: %v", status)
	}
	h.upstream.set(func() {
		if h.upstream.clears != 1 {
			t.Errorf("text.clear sent %d times", h.upstream.clears)
		}
		// The greeting was heard, so the model knows it was said.
		if got := roles(h.upstream.prompts[0]); got != "system assistant user" {
			t.Errorf("prompt roles %q", got)
		}
	})
}

// The client plays in real time what the server sent at once, so speech after
// response.completed can still cut a reply off.
func TestInterruptAfterCompletion(t *testing.T) {
	h := newHarness(t, nil)
	h.upstream.set(func() {
		h.upstream.audio = 20 * time.Second
		h.upstream.transcripts = []string{"Thôi", "Rồi sao nữa?"}
	})
	c := h.call(nil, "")
	c.send(map[string]any{"type": "input_text.create", "text": "Kể chuyện đi"})
	c.until("response.completed")
	c.turn()
	c.until("transcript.completed")
	c.until("response.completed")
	h.upstream.set(func() {
		messages := h.upstream.prompts[1]
		if got := messages[2].Content; got != "😆 Chào bạn nhé!" {
			t.Errorf("remembered %q, but only the first sentence was heard", got)
		}
	})
}

func TestPauseContinuesTheTurn(t *testing.T) {
	h := newHarness(t, nil)
	hold := make(chan struct{})
	h.upstream.set(func() { h.upstream.hold, h.upstream.transcripts = hold, []string{"Hôm nay", "trời đẹp quá"} })
	c := h.call(nil, "")
	c.turn()
	c.until("response.created")
	c.speak(true, 800*time.Millisecond)
	if status := c.until("response.completed")["status"]; status != "cancelled" {
		t.Errorf("status %v", status)
	}
	c.until("input_audio.speech_started")
	close(hold)
	h.upstream.set(func() { h.upstream.hold = nil })
	time.Sleep(100 * time.Millisecond)
	c.speak(false, 800*time.Millisecond)
	if got := c.until("transcript.completed")["transcript"]; got != "Hôm nay trời đẹp quá" {
		t.Errorf("transcript %q", got)
	}
	if status := c.until("response.completed")["status"]; status != "completed" {
		t.Errorf("status %v", status)
	}
}

// The answer is prepared while the silence is still too short to end the turn,
// and dropped without a trace if the user goes on.
func TestAnswerIsPreparedDuringSilence(t *testing.T) {
	h := newHarness(t, nil)
	h.upstream.set(func() { h.upstream.transcripts = []string{"Mình thích", "màu đỏ."} })
	prompts := func() (n int) { h.upstream.set(func() { n = len(h.upstream.prompts) }); return n }
	waitFor := func(n int) {
		t.Helper()
		for range 200 {
			if prompts() >= n {
				time.Sleep(50 * time.Millisecond) // Let the audio arrive too.
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("the model was asked %d times, want %d", prompts(), n)
	}
	c := h.call(nil, "")
	c.speak(true, 800*time.Millisecond)
	c.speak(false, 280*time.Millisecond)
	waitFor(1)
	c.speak(true, 800*time.Millisecond)
	c.speak(false, 280*time.Millisecond)
	waitFor(2)
	c.speak(false, 400*time.Millisecond)
	if got := c.until("transcript.completed")["transcript"]; got != "Mình thích màu đỏ." {
		t.Errorf("transcript %q", got)
	}
	if got := c.until("response.completed"); got["status"] != "completed" || got["text"] != "😆 Chào bạn nhé! Mình khỏe lắm." {
		t.Errorf("completed %v", got)
	}
	c.log = slices.DeleteFunc(c.log, func(kind string) bool { return kind == "response.text.delta" })
	want := []string{
		"session.created", "conversation.created",
		"input_audio.speech_started", "input_audio.speech_stopped", "response.created",
		"transcript.completed", "response.emotion",
		"output_audio.started", "output_audio.sentence_start", "audio", "output_audio.sentence_start", "audio",
		"output_audio.stopped", "response.completed",
	}
	if !slices.Equal(c.log, want) {
		t.Errorf("events\n got %v\nwant %v", c.log, want)
	}
	h.upstream.set(func() {
		last := h.upstream.prompts[1]
		if roles(last) != "system user" || last[1].Content != "Mình thích màu đỏ." {
			t.Errorf("prompt %v", last)
		}
	})
}

func TestNoSpeech(t *testing.T) {
	for name, transcripts := range map[string][]string{"empty transcript": {""}, "no transcript": nil} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.upstream.set(func() { h.upstream.transcripts = transcripts })
			c := h.call(nil, "")
			c.turn()
			if code := errorCode(c.until("error")); code != voice.CodeNoSpeech {
				t.Errorf("code %s", code)
			}
			if status := c.until("response.completed")["status"]; status != "failed" {
				t.Errorf("status %v", status)
			}
			// The call goes on.
			c.send(map[string]any{"type": "input_text.create", "text": "Alo"})
			if status := c.until("response.completed")["status"]; status != "completed" {
				t.Errorf("status %v", status)
			}
		})
	}
}

// character-ios resends typed text after canceling the reply in progress.
func TestTextDuringReply(t *testing.T) {
	h := newHarness(t, nil)
	h.upstream.set(func() { h.upstream.audio, h.upstream.endless = time.Second, true })
	c := h.call(nil, "")
	c.send(map[string]any{"type": "input_text.create", "text": "Một"})
	c.untilAudio()
	h.upstream.set(func() { h.upstream.endless = false })
	c.send(map[string]any{"type": "input_text.create", "text": "Hai"})
	if code := errorCode(c.until("error")); code != voice.CodeResponseInProgress {
		t.Errorf("code %s", code)
	}
	c.send(map[string]any{"type": "response.cancel"})
	if status := c.until("response.completed")["status"]; status != "cancelled" {
		t.Errorf("status %v", status)
	}
	c.send(map[string]any{"type": "response.cancel"}) // Nothing to cancel: no event.
	c.send(map[string]any{"type": "input_text.create", "text": "Hai"})
	if event, _ := c.next(); event["type"] != "response.created" {
		t.Errorf("got %v", event)
	}
	if status := c.until("response.completed")["status"]; status != "completed" {
		t.Errorf("status %v", status)
	}
}

func TestUpstreamFailureKeepsTheCall(t *testing.T) {
	h := newHarness(t, nil)
	h.upstream.set(func() { h.upstream.replyStatus = 503 })
	c := h.call(nil, "")
	c.send(map[string]any{"type": "input_text.create", "text": "Alo"})
	if code := errorCode(c.until("error")); code != voice.CodeUpstream {
		t.Errorf("code %s", code)
	}
	if status := c.until("response.completed")["status"]; status != "failed" {
		t.Errorf("status %v", status)
	}
	c.send(map[string]any{"type": "ping"})
	c.until("pong")
}

func TestUnheardReplyIsForgotten(t *testing.T) {
	h := newHarness(t, nil)
	h.upstream.set(func() { h.upstream.audio, h.upstream.endless = 0, true })
	c := h.call(nil, "")
	c.send(map[string]any{"type": "input_text.create", "text": "Một"})
	c.until("response.text.delta")
	h.upstream.set(func() { h.upstream.audio, h.upstream.endless = 20*time.Millisecond, false })
	c.send(map[string]any{"type": "response.cancel"})
	if completed := c.until("response.completed"); completed["status"] != "cancelled" || completed["text"] != nil {
		t.Errorf("completed %v", completed)
	}
	c.send(map[string]any{"type": "input_text.create", "text": "Hai"})
	c.until("response.completed")
	h.upstream.set(func() {
		messages := h.upstream.prompts[1]
		if got := roles(messages); got != "system user" || messages[1].Content != "Một\nHai" {
			t.Errorf("prompt %v", messages)
		}
	})
}

func TestRecognitionReconnects(t *testing.T) {
	h := newHarness(t, nil)
	h.upstream.set(func() { h.upstream.dropSTT, h.upstream.transcripts = true, []string{"Alo"} })
	c := h.call(nil, "")
	c.turn()
	if got := c.until("transcript.completed")["transcript"]; got != "Alo" {
		t.Errorf("transcript %q", got)
	}
}

func TestContinueConversation(t *testing.T) {
	h := newHarness(t, nil)
	first := h.call(nil, "")
	id := first.until("conversation.created")["conversation_id"].(string)
	first.send(map[string]any{"type": "input_text.create", "text": "Mình tên An"})
	first.until("response.completed")
	first.conn.Close(websocket.StatusNormalClosure, "client_closed")

	second := h.call(nil, id)
	second.send(map[string]any{"type": "input_text.create", "text": "Mình tên gì?"})
	second.until("response.completed")
	h.upstream.set(func() {
		if got := roles(h.upstream.prompts[1]); got != "system user assistant user" {
			t.Errorf("prompt roles %q", got)
		}
	})

	// Someone else's conversation does not exist for this user.
	_, grant := h.create(apiKey, body(func(b map[string]any) { b["external_user_id"] = "character:2" }))
	other := h.dial("")
	other.send(map[string]any{"type": "session.start", "token": grant["token"], "conversation_id": id})
	if status, code := other.closed(); status != websocket.StatusPolicyViolation || code != voice.CodeConversationNotFound {
		t.Errorf("closed with %d %s", status, code)
	}
}

func TestRefusals(t *testing.T) {
	h := newHarness(t, func(_ *voice.Engine, c *Config) { c.MaxSessions = 1 })
	_, used := h.create(apiKey, body(nil))
	_, spare := h.create(apiKey, body(nil))

	stranger := h.dial("https://evil.example")
	if status, _ := stranger.closed(); status != websocket.StatusPolicyViolation {
		t.Errorf("origin: closed with %d", status)
	}
	early := h.dial("")
	early.send(map[string]any{"type": "ping"})
	if status, code := early.closed(); status != websocket.StatusPolicyViolation || code != voice.CodeInvalidEventOrder {
		t.Errorf("order: closed with %d %s", status, code)
	}
	open := h.dial("https://mochi.example")
	open.send(map[string]any{"type": "session.start", "token": used["token"]})
	open.until("session.created")
	again := h.dial("")
	again.send(map[string]any{"type": "session.start", "token": used["token"]})
	if _, code := again.closed(); code != voice.CodeInvalidToken {
		t.Errorf("used token: %s", code)
	}
	full := h.dial("")
	full.send(map[string]any{"type": "session.start", "token": spare["token"]})
	if _, code := full.closed(); code != voice.CodeRateLimited {
		t.Errorf("full: %s", code)
	}
	if status, _ := h.create(apiKey, body(nil)); status != http.StatusTooManyRequests {
		t.Errorf("full: create gives %d", status)
	}
}

func TestLimits(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		h := newHarness(t, func(e *voice.Engine, _ *Config) { e.Limits.Idle = 200 * time.Millisecond })
		c := h.call(nil, "")
		if status, code := c.closed(); status != websocket.StatusPolicyViolation || code != voice.CodeIdle {
			t.Errorf("closed with %d %s", status, code)
		}
	})
	t.Run("events", func(t *testing.T) {
		h := newHarness(t, func(e *voice.Engine, _ *Config) { e.Limits.EventBurst = 5 })
		c := h.call(nil, "")
		for range 10 {
			_ = c.conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"ping"}`))
		}
		if status, code := c.closed(); status != websocket.StatusPolicyViolation || code != voice.CodeEventRate {
			t.Errorf("closed with %d %s", status, code)
		}
	})
	t.Run("shutdown", func(t *testing.T) {
		h := newHarness(t, nil)
		c := h.call(nil, "")
		h.stop()
		if status, _ := c.closed(); status != websocket.StatusGoingAway {
			t.Errorf("closed with %d", status)
		}
	})
}

func roles(messages []deepseek.Message) string {
	var names []string
	for _, m := range messages {
		names = append(names, m.Role)
	}
	return strings.Join(names, " ")
}
