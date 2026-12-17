// Package voice runs one spoken conversation over a WebSocket: it finds the
// user's turns, transcribes them, asks the model and speaks the answer.
package voice

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/assistant-core/character-server/internal/deepseek"
	"github.com/assistant-core/character-server/internal/xai"
)

const (
	// MaxBinary is the largest audio message a client may send.
	MaxBinary = 256 << 10
	maxJSON   = 16 << 10

	// Longest wait for a transcript after the user stops.
	transcriptTimeout = 3 * time.Second
	writeTimeout      = 10 * time.Second
	closeTimeout      = 6 * time.Second
	// Words may begin slightly before the detector notices the speech.
	wordSlack = 0.3 // seconds
)

// Limits end a call that runs away.
type Limits struct {
	Idle       time.Duration
	InputAudio time.Duration
	// EventRate and ByteRate are per second, with their bursts.
	EventRate, EventBurst float64
	ByteRate, ByteBurst   float64
}

// DefaultLimits are the documented /v1/voice limits.
var DefaultLimits = Limits{
	Idle:       2 * time.Minute,
	InputAudio: 15 * time.Minute,
	EventRate:  50, EventBurst: 150,
	ByteRate: 10 << 20 / 60.0, ByteBurst: 10 << 20,
}

// Engine is what every call shares.
type Engine struct {
	XAI     xai.Client
	Chat    *deepseek.Client
	Voice   string
	Persona string
	// Greeting is what the character says first in a language; "" for nothing.
	Greeting func(language string) string
	// NewVAD returns the speech probability function of one call, for frames
	// of 512 samples at 16 kHz.
	NewVAD func() (func([]float32) float32, error)
	Limits Limits
}

// Options are the settings of one call.
type Options struct {
	SessionID    string
	Conversation *Conversation
	// Continuing is set when the conversation began in an earlier call.
	Continuing  bool
	Language    string
	Emotion     bool
	Metrics     bool
	MaxDuration time.Duration
}

// session is one call. Everything below the channels belongs to the loop in
// run; other goroutines only send to it.
type session struct {
	engine  *Engine
	options Options
	conn    *websocket.Conn
	log     *slog.Logger
	ctx     context.Context

	in       chan clientMessage
	out      chan outgoing
	replies  chan replyEvent
	listener *listener
	speaker  *speaker

	sequence   int
	closed     bool
	inputOpen  bool
	input      int64 // samples received
	lastActive time.Time
	detector   *turnDetector
	turn       *userTurn
	// transcriptDue fires when a transcript has taken too long.
	transcriptDue <-chan time.Time
	reply         *reply
	draft         *draft // the answer to turn, if its words are known
	// last is the latest finished reply: the client may still be playing it.
	last *reply
	// playingUntil is when the client runs out of audio, as it plays in real
	// time what arrives faster.
	playingUntil time.Time
}

// userTurn is one spoken turn, from speech_started to its transcript.
type userTurn struct {
	start, stop float64 // seconds into the call
	paused      bool    // the user is silent; a transcript was requested
	settled     bool    // every requested transcript has arrived
	waiting     bool    // the user stopped; the transcript is due
	asked, got  int     // transcripts requested and received
	text        []string
}

type clientMessage struct {
	binary  bool
	data    []byte
	refused string // error code: the client broke a limit
}

type outgoing struct {
	event  Event
	audio  []byte
	code   websocket.StatusCode // ends the call
	reason string
}

// Run serves the call until either side ends it.
func (e *Engine) Run(ctx context.Context, conn *websocket.Conn, options Options) {
	log := slog.With("session", options.SessionID)
	probability, err := e.NewVAD()
	if err != nil {
		log.Error("vad_failed", "error", err)
		conn.Close(websocket.StatusInternalError, "internal_error")
		return
	}
	callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	tts := e.XAI.NewTTS(options.Language, e.Voice)
	defer tts.Close()
	s := &session{
		engine: e, options: options, conn: conn, log: log, ctx: callCtx,
		in:         make(chan clientMessage, 64),
		out:        make(chan outgoing, 256),
		replies:    make(chan replyEvent),
		listener:   newListener(e.XAI, options.Language),
		detector:   &turnDetector{probability: probability},
		lastActive: time.Now(),
	}
	s.speaker = &speaker{chat: e.Chat, tts: tts, emit: s.fromReply}

	written := make(chan struct{})
	go func() {
		defer close(written)
		defer cancel()
		s.writeLoop()
	}()
	go s.readLoop()

	started := time.Now()
	log.Info("call_started", "language", options.Language, "continuing", options.Continuing)
	s.run(ctx)
	if s.reply != nil {
		s.reply.cancel()
	}
	s.dropDraft()
	// Let the last messages out, the reason for closing above all.
	close(s.out)
	select {
	case <-written:
	case <-time.After(closeTimeout):
	}
	conn.CloseNow()
	log.Info("call_ended", "seconds", int(time.Since(started).Seconds()))
}

func (s *session) run(server context.Context) {
	created := Event{"type": "session.created", "session_id": s.options.SessionID}
	if s.options.Continuing {
		created["conversation_id"] = s.options.Conversation.ID
	}
	s.send(created)
	if !s.options.Continuing {
		s.send(Event{"type": "conversation.created", "conversation_id": s.options.Conversation.ID})
	}

	deaf := make(chan error, 1)
	go func() { deaf <- s.listener.run(s.ctx) }()
	go s.warm()
	if greeting := s.engine.Greeting(s.options.Language); greeting != "" && !s.options.Continuing {
		s.startReply(func(ctx context.Context, id string) { s.speaker.say(ctx, id, greeting) })
	}

	deadline := time.After(s.options.MaxDuration)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for !s.closed {
		select {
		case message, ok := <-s.in:
			if !ok {
				return // The client is gone.
			}
			s.onClient(message)
		case transcript := <-s.listener.out:
			s.onTranscript(transcript)
		case <-s.transcriptDue:
			s.finishTurn()
		case event := <-s.replies:
			s.onReply(event)
		case <-tick.C:
			if s.reply != nil || s.turn != nil || time.Now().Before(s.playingUntil) {
				s.lastActive = time.Now()
			} else if time.Since(s.lastActive) > s.engine.Limits.Idle {
				s.end(websocket.StatusPolicyViolation, CodeIdle, "Nothing happened for a while", false)
			}
		case <-deadline:
			s.end(websocket.StatusPolicyViolation, CodeDuration, "The session reached its maximum length", false)
		case err := <-deaf:
			if s.ctx.Err() == nil {
				s.log.Error("stt_failed", "error", err)
				s.end(websocket.StatusInternalError, CodeUpstream, "Speech recognition is unavailable", true)
			}
			return
		case <-server.Done():
			s.put(outgoing{code: websocket.StatusGoingAway, reason: "server_shutdown"})
			return
		case <-s.ctx.Done():
			return
		}
	}
}

// --- client messages ---

func (s *session) onClient(message clientMessage) {
	if message.refused != "" {
		s.end(websocket.StatusPolicyViolation, message.refused, "The client sent too much", false)
		return
	}
	if message.binary {
		s.onAudio(message.data)
		return
	}
	var event ClientEvent
	if err := json.Unmarshal(message.data, &event); err != nil {
		s.send(ErrorEvent(CodeInvalidEvent, "The message is not valid JSON", false))
		return
	}
	if event.Type == "ping" {
		s.send(Event{"type": "pong"})
		return
	}
	s.lastActive = time.Now()
	switch event.Type {
	case "input_audio.start":
		s.inputOpen = true
	case "input_text.create":
		s.onText(strings.TrimSpace(event.Text))
	case "response.cancel":
		if s.reply != nil {
			s.dropTurn()
			s.cancelReply()
		}
	default:
		s.send(ErrorEvent(CodeInvalidEvent, "Unsupported event", false))
	}
}

func (s *session) onText(text string) {
	if text == "" {
		s.send(ErrorEvent(CodeInvalidEvent, "text is empty", false))
		return
	}
	if s.reply != nil {
		s.send(ErrorEvent(CodeResponseInProgress, "Cancel the response first", true))
		return
	}
	s.dropTurn()
	s.startReply(s.answer(text))
	s.options.Conversation.add("user", text)
	s.reply.timing.transcribed = time.Now()
}

func (s *session) onAudio(pcm []byte) {
	if !s.inputOpen {
		s.send(ErrorEvent(CodeInvalidEventOrder, "Send input_audio.start before audio", false))
		return
	}
	pcm = pcm[:len(pcm)&^1]
	if len(pcm) == 0 {
		return
	}
	s.input += int64(len(pcm) / 2)
	if time.Duration(s.input)*time.Second/InputRate > s.engine.Limits.InputAudio {
		s.end(websocket.StatusPolicyViolation, CodeAudioLimit, "Too much input audio", false)
		return
	}
	s.hear(pcm)
	s.detector.push(pcm, func() bool { return time.Now().Before(s.playingUntil) }, func(e edge, at int64) {
		s.lastActive = time.Now()
		switch e {
		case speechStarted:
			s.onSpeechStarted(at)
		case speechPaused:
			s.onSpeechPaused(at)
		case speechResumed:
			s.onSpeechResumed()
		case speechStopped:
			s.onSpeechStopped(at)
		}
	})
}

// hear queues audio for recognition, or a finalize request when empty.
func (s *session) hear(audio heardAudio) {
	select {
	case s.listener.in <- audio:
	case <-s.ctx.Done():
	}
}

// --- turns ---

func (s *session) onSpeechStarted(at int64) {
	if s.turn != nil && s.turn.waiting {
		// Only a pause: the turn goes on and its next transcript adds to
		// what is already there.
		s.turn.waiting, s.turn.paused, s.turn.settled = false, false, false
		s.transcriptDue = nil
		s.cancelReply()
	} else {
		if s.reply != nil {
			s.cancelReply()
		} else {
			s.forgetUnheard()
		}
		s.turn = &userTurn{start: float64(at) / InputRate}
	}
	s.send(Event{"type": "input_audio.speech_started"})
	// Reconnect now if a connection is stale, not when it is needed.
	go s.warm()
}

// onSpeechPaused asks for the words so far: if the user is done, the answer is
// on its way by the time the silence is long enough to be sure.
func (s *session) onSpeechPaused(at int64) {
	if s.turn == nil {
		return // Dropped meanwhile, for example by a typed message.
	}
	s.turn.stop = float64(at) / InputRate
	s.turn.paused, s.turn.settled = true, false
	s.turn.asked++
	s.hear(nil)
}

func (s *session) onSpeechResumed() {
	if s.turn != nil {
		s.turn.paused, s.turn.settled = false, false
		s.dropDraft()
	}
}

func (s *session) onSpeechStopped(at int64) {
	if s.turn == nil {
		return
	}
	now := time.Now()
	s.turn.waiting = true
	s.send(Event{"type": "input_audio.speech_stopped"})
	if s.draft != nil {
		s.reply = s.draft.reply
	} else {
		s.reply = newReply()
	}
	s.reply.timing.speechEnd = now.Add(-time.Duration(s.detector.position-at) * time.Second / InputRate)
	s.reply.timing.committed = now
	s.announceReply()
	if s.turn.settled {
		s.finishTurn()
	} else {
		s.transcriptDue = time.After(transcriptTimeout)
	}
}

func (s *session) onTranscript(transcript xai.Transcript) {
	turn := s.turn
	if turn == nil {
		return
	}
	// The stream also carries sounds too short to be a turn. Keep only what
	// was said since this turn began.
	from := turn.start - wordSlack
	text := strings.TrimSpace(transcript.Text)
	if len(transcript.Words) == 0 {
		if transcript.End < from {
			text = ""
		}
	} else if transcript.Words[0].End < from {
		var words []string
		for _, word := range transcript.Words {
			if word.End >= from {
				words = append(words, word.Text)
			}
		}
		text = strings.Join(words, " ")
	}
	if text != "" {
		turn.text = append(turn.text, text)
		turn.got++
	}
	if !turn.paused || turn.got < turn.asked && transcript.End < turn.stop-wordSlack {
		return // More is coming.
	}
	turn.settled = true
	if turn.waiting {
		s.finishTurn()
		return
	}
	text = turn.words()
	if s.draft != nil && s.draft.text != text {
		s.dropDraft()
	}
	if text != "" && s.draft == nil {
		s.draft = &draft{reply: newReply(), text: text}
		s.draft.reply.timing.transcribed = time.Now()
		s.produce(s.draft.reply, s.answer(text))
	}
}

// finishTurn answers the turn with the words received so far.
func (s *session) finishTurn() {
	s.transcriptDue = nil
	if s.turn == nil || !s.turn.waiting {
		return
	}
	text, prepared := s.turn.words(), s.draft
	s.turn, s.draft = nil, nil
	if text == "" {
		s.finishReply(statusFailed, ErrorEvent(CodeNoSpeech, "No words were heard", true))
		return
	}
	s.send(Event{"type": "transcript.completed", "transcript": text})
	if prepared == nil {
		s.reply.timing.transcribed = time.Now()
		s.produce(s.reply, s.answer(text))
		s.options.Conversation.add("user", text)
		return
	}
	s.options.Conversation.add("user", text)
	for _, event := range prepared.held {
		s.onReply(event)
	}
}

func (t *userTurn) words() string { return strings.Join(t.text, " ") }

// dropTurn forgets the current spoken turn.
func (s *session) dropTurn() {
	if s.turn != nil && !s.turn.waiting {
		s.send(Event{"type": "input_audio.speech_stopped"})
	}
	s.turn, s.transcriptDue = nil, nil
	s.dropDraft()
}

// dropDraft stops preparing an answer. The client never knew about it.
func (s *session) dropDraft() {
	if s.draft != nil {
		s.draft.reply.cancel()
		s.draft = nil
	}
}

// --- replies ---

func newReply() *reply { return &reply{id: NewID("resp"), cancel: func() {}} }

// announceReply tells the client about the current response.
func (s *session) announceReply() {
	s.send(Event{"type": "response.created", "response_id": s.reply.id})
}

type replyWork func(ctx context.Context, id string)

func (s *session) startReply(work replyWork) {
	s.reply = newReply()
	s.announceReply()
	s.produce(s.reply, work)
}

// produce runs the work that gives r its content.
func (s *session) produce(r *reply, work replyWork) {
	ctx, cancel := context.WithTimeout(s.ctx, replyTimeout)
	r.cancel = cancel
	go func() {
		defer cancel()
		work(ctx, r.id)
	}()
}

// answer is the work of replying to text, which is not in the history yet.
func (s *session) answer(text string) replyWork {
	messages := s.options.Conversation.prompt(s.system(), text)
	return func(ctx context.Context, id string) { s.speaker.answer(ctx, id, messages) }
}

func (s *session) system() string {
	language := "Vietnamese"
	if s.options.Language == "en" {
		language = "English"
	}
	prompt := strings.TrimSpace(s.engine.Persona) + "\n\nAlways speak " + language + "."
	if s.options.Emotion {
		prompt += "\n\n" + emotionPrompt
	}
	return prompt
}

// fromReply passes an event from a reply's goroutine to the loop.
func (s *session) fromReply(ctx context.Context, event replyEvent) error {
	if err := ctx.Err(); err != nil && !event.done {
		return err
	}
	event.at = time.Now()
	select {
	case s.replies <- event:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *session) onReply(event replyEvent) {
	if s.draft != nil && s.draft.reply.id == event.id {
		s.draft.held = append(s.draft.held, event)
		return
	}
	r := s.reply
	if r == nil || r.id != event.id {
		return // Left over from a canceled reply.
	}
	now := time.Now()
	switch {
	case event.done:
		var failure Event
		if event.err != nil {
			s.log.Error("reply_failed", "error", event.err)
			failure = ErrorEvent(CodeUpstream, "The reply could not be produced", true)
		}
		s.finishReply(event.status, failure)
	case event.emotion != "":
		if s.options.Emotion {
			s.sendReply(Event{"type": "response.emotion", "emotion": event.emotion, "emoji": event.emoji})
		}
	case event.delta != "":
		mark(&r.timing.firstText, event.at)
		r.text.WriteString(event.delta)
		s.sendReply(Event{"type": "response.text.delta", "delta": event.delta})
	case event.sentence != nil:
		mark(&r.timing.speechAsked, event.asked)
		if !r.started {
			r.started = true
			s.sendReply(Event{"type": "output_audio.started"})
		}
		r.spoken = append(r.spoken, spokenSentence{text: event.sentence.display, playsAt: later(now, s.playingUntil)})
		s.sendReply(Event{
			"type": "output_audio.sentence_start",
			"text": event.sentence.spoken, "display_text": event.sentence.display,
		})
	case len(event.audio) > 0:
		mark(&r.timing.firstAudio, now)
		length := time.Duration(len(event.audio)/2) * time.Second / OutputRate
		s.playingUntil = later(now, s.playingUntil).Add(length)
		s.put(outgoing{audio: event.audio})
	}
}

// finishReply ends the current response by itself, after failure if it failed.
func (s *session) finishReply(status string, failure Event) {
	r := s.reply
	if failure != nil {
		s.send(failure)
	}
	if r.started {
		s.sendReply(Event{"type": "output_audio.stopped"})
	}
	completed := Event{"type": "response.completed", "status": status}
	text := strings.TrimSpace(r.text.String())
	if status == statusFailed {
		text = r.heard(later(time.Now(), s.playingUntil))
	}
	s.save(completed, text)
	s.sendReply(completed)
	if s.options.Metrics && status == statusCompleted {
		s.send(r.timing.event(r.id))
	}
	s.reply, s.last = nil, r
}

// cancelReply ends the current response early. The client drops the audio it
// has not played, so only the part it did play is remembered.
func (s *session) cancelReply() {
	r := s.reply
	r.cancel()
	if r.started {
		s.sendReply(Event{"type": "output_audio.stopped"})
	}
	completed := Event{"type": "response.completed", "status": statusCancelled}
	s.save(completed, r.heard(time.Now()))
	s.sendReply(completed)
	s.reply, s.last, s.playingUntil = nil, nil, time.Time{}
}

func (s *session) save(completed Event, text string) {
	if text == "" {
		return
	}
	s.options.Conversation.add("assistant", text)
	completed["message_id"] = NewID("msg")
	completed["text"] = text
}

// forgetUnheard handles speech over a reply that is complete here but still
// playing at the client, which now stops it.
func (s *session) forgetUnheard() {
	now := time.Now()
	if s.last != nil && now.Before(s.playingUntil) {
		s.options.Conversation.amendReply(s.last.heard(now))
	}
	s.last, s.playingUntil = nil, time.Time{}
}

// warm opens connections that the next reply will need.
func (s *session) warm() {
	go s.engine.Chat.Warm(s.ctx)
	if err := s.speaker.tts.Warm(s.ctx); err != nil && s.ctx.Err() == nil {
		s.log.Warn("tts_warm_failed", "error", err)
	}
}

// --- socket ---

// sendReply sends an event that belongs to the current response.
func (s *session) sendReply(event Event) {
	event["response_id"] = s.reply.id
	s.send(event)
}

func (s *session) send(event Event) {
	s.sequence++
	event["sequence"] = s.sequence
	s.put(outgoing{event: event})
}

// end closes the call after telling the client why.
func (s *session) end(status websocket.StatusCode, code, message string, retryable bool) {
	s.log.Info("call_closing", "code", code)
	s.send(ErrorEvent(code, message, retryable))
	s.put(outgoing{code: status, reason: strings.ToLower(code)})
	s.closed = true
}

func (s *session) put(message outgoing) {
	select {
	case s.out <- message:
	case <-s.ctx.Done():
	}
}

func (s *session) writeLoop() {
	for message := range s.out {
		if message.code != 0 {
			s.conn.Close(message.code, message.reason)
			return
		}
		kind, data := websocket.MessageBinary, message.audio
		if message.event != nil {
			kind = websocket.MessageText
			var err error
			if data, err = json.Marshal(message.event); err != nil {
				s.log.Error("encode_failed", "error", err)
				continue
			}
		}
		ctx, cancel := context.WithTimeout(s.ctx, writeTimeout)
		err := s.conn.Write(ctx, kind, data)
		cancel()
		if err != nil {
			return
		}
	}
}

func (s *session) readLoop() {
	defer close(s.in)
	limits := s.engine.Limits
	events := newBucket(limits.EventRate, limits.EventBurst)
	bytes := newBucket(limits.ByteRate, limits.ByteBurst)
	for {
		kind, data, err := s.conn.Read(s.ctx)
		if err != nil {
			return
		}
		message := clientMessage{binary: kind == websocket.MessageBinary, data: data}
		switch {
		case !events.take(1):
			message.refused = CodeEventRate
		case !bytes.take(float64(len(data))):
			message.refused = CodeByteRate
		case !message.binary && len(data) > maxJSON:
			message.refused = CodeEventTooLarge
		}
		select {
		case s.in <- message:
		case <-s.ctx.Done():
			return
		}
		if message.refused != "" {
			// Discard the rest: the close handshake needs a reader.
			for err == nil {
				_, _, err = s.conn.Read(s.ctx)
			}
			return
		}
	}
}

// bucket is a token bucket.
type bucket struct {
	rate, burst, tokens float64
	last                time.Time
}

func newBucket(rate, burst float64) *bucket {
	return &bucket{rate: rate, burst: burst, tokens: burst, last: time.Now()}
}

func (b *bucket) take(n float64) bool {
	now := time.Now()
	b.tokens = min(b.burst, b.tokens+now.Sub(b.last).Seconds()*b.rate)
	b.last = now
	if b.tokens < n {
		return false
	}
	b.tokens -= n
	return true
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// NewID returns a random identifier such as "resp_4f1a…".
func NewID(prefix string) string {
	var random [16]byte
	rand.Read(random[:]) // Never fails: see crypto/rand.
	return prefix + "_" + hex.EncodeToString(random[:])
}
