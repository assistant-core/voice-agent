// Package api serves the voice protocol: a backend creates a session with the
// API key, then the client opens the WebSocket with the session's token.
package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/assistant-core/character-server/internal/deepseek"
	"github.com/assistant-core/character-server/internal/voice"
)

const (
	tokenTTL     = 2 * time.Minute
	startTimeout = 15 * time.Second
	maxBody      = 64 << 10
	// Session length in seconds.
	minSession = 10
	maxSession = 1800
)

// Config is what the API needs besides the voice engine.
type Config struct {
	APIKey         string
	PublicURL      *url.URL
	AllowedOrigins []string
	Language       string
	MaxSessions    int
}

// Server handles the HTTP routes.
type Server struct {
	config        Config
	engine        *voice.Engine
	conversations *voice.Conversations
	tokens        tokens
	// slots holds one entry per open call.
	slots chan struct{}
	// lifetime ends when the server shuts down; calls tracks open ones.
	lifetime context.Context
	calls    sync.WaitGroup
}

// New returns a server whose calls end with lifetime.
func New(lifetime context.Context, config Config, engine *voice.Engine) *Server {
	return &Server{
		config: config, engine: engine, lifetime: lifetime,
		conversations: voice.NewConversations(),
		tokens:        tokens{pending: make(map[string]grant)},
		slots:         make(chan struct{}, config.MaxSessions),
	}
}

// Handler returns the routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/voice/sessions", s.createSession)
	mux.HandleFunc("GET /v1/voice", s.serveVoice)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		respond(w, http.StatusOK, map[string]bool{"ok": true})
	})
	return mux
}

// Wait blocks until every call has ended.
func (s *Server) Wait() { s.calls.Wait() }

type audioFormat struct {
	Codec      string `json:"codec"`
	SampleRate int    `json:"sample_rate_hz"`
	Channels   int    `json:"channels"`
}

type sessionRequest struct {
	ExternalUserID string       `json:"external_user_id"`
	Mode           string       `json:"mode"`
	TurnDetection  string       `json:"turn_detection"`
	Input          *audioFormat `json:"input_audio_format"`
	Output         *audioFormat `json:"output_audio_format"`
	ConversationID string       `json:"conversation_id"`
	MaxSeconds     *int         `json:"max_session_seconds"`
	IncludeMetrics bool         `json:"include_metrics"`
	Emotion        bool         `json:"emotion"`
	Language       string       `json:"language"`
}

// problem says what this server does not support, or "".
func (r *sessionRequest) problem() string {
	switch {
	case r.ExternalUserID == "" || len(r.ExternalUserID) > 256:
		return "external_user_id must have 1 to 256 characters"
	case r.Mode != "standard":
		return "mode must be standard"
	case r.TurnDetection != "" && r.TurnDetection != "server_vad":
		return "turn_detection must be server_vad"
	case r.Input == nil || *r.Input != audioFormat{"pcm_s16le", voice.InputRate, 1}:
		return "input_audio_format must be pcm_s16le, 16000 Hz, 1 channel"
	case r.Output == nil || *r.Output != audioFormat{"pcm_s16le", voice.OutputRate, 1}:
		return "output_audio_format must be pcm_s16le, 24000 Hz, 1 channel"
	case r.Language != "" && r.Language != "vi" && r.Language != "en":
		return "language must be vi or en"
	case r.MaxSeconds != nil && (*r.MaxSeconds < minSession || *r.MaxSeconds > maxSession):
		return "max_session_seconds must be from 10 to 1800"
	}
	return ""
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) {
	key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !sameSecret(key, s.config.APIKey) {
		fail(w, http.StatusUnauthorized, "UNAUTHORIZED", "The API key is missing or wrong")
		return
	}
	var request sessionRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&request); err != nil {
		fail(w, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "The body is not valid JSON")
		return
	}
	if problem := request.problem(); problem != "" {
		fail(w, http.StatusUnprocessableEntity, "VALIDATION_ERROR", problem)
		return
	}
	if request.ConversationID != "" && s.conversations.Get(request.ConversationID, request.ExternalUserID) == nil {
		fail(w, http.StatusNotFound, voice.CodeConversationNotFound, "No such conversation")
		return
	}
	if len(s.slots) == cap(s.slots) {
		w.Header().Set("Retry-After", "30")
		fail(w, http.StatusTooManyRequests, voice.CodeRateLimited, "Every session is in use")
		return
	}
	if request.Language == "" {
		request.Language = s.config.Language
	}

	g := grant{id: voice.NewID("sess"), request: request, expires: time.Now().Add(tokenTTL)}
	token := s.tokens.issue(g)
	socket := *s.config.PublicURL.JoinPath("v1/voice")
	socket.Scheme = strings.Replace(socket.Scheme, "http", "ws", 1)
	respond(w, http.StatusCreated, map[string]string{
		"id":            g.id,
		"model":         deepseek.Model,
		"token":         token,
		"expires_at":    g.expires.UTC().Format(time.RFC3339),
		"websocket_url": socket.String(),
	})
}

func (s *Server) serveVoice(w http.ResponseWriter, r *http.Request) {
	s.calls.Add(1)
	defer s.calls.Done()
	// Origins are checked below, to refuse with the documented close code.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return // Accept has answered the request.
	}
	defer conn.CloseNow()
	conn.SetReadLimit(voice.MaxBinary)

	// Browsers always send Origin. Native apps send none, and their token is
	// all that counts.
	if origin := r.Header.Get("Origin"); origin != "" && !slices.Contains(s.config.AllowedOrigins, origin) {
		slog.Warn("origin_refused", "origin", origin)
		conn.Close(websocket.StatusPolicyViolation, "origin_not_allowed")
		return
	}
	refuse := func(code, message string, retryable bool) {
		event := voice.ErrorEvent(code, message, retryable)
		event["sequence"] = 1
		data, _ := json.Marshal(event)
		ctx, cancel := context.WithTimeout(s.lifetime, startTimeout)
		defer cancel()
		if conn.Write(ctx, websocket.MessageText, data) == nil {
			conn.Close(websocket.StatusPolicyViolation, strings.ToLower(code))
		}
	}

	ctx, cancel := context.WithTimeout(s.lifetime, startTimeout)
	kind, data, err := conn.Read(ctx)
	cancel()
	if err != nil {
		return
	}
	var start voice.ClientEvent
	if kind != websocket.MessageText || json.Unmarshal(data, &start) != nil {
		refuse(voice.CodeInvalidEvent, "The first message must be session.start", false)
		return
	}
	if start.Type != "session.start" {
		refuse(voice.CodeInvalidEventOrder, "The first message must be session.start", false)
		return
	}
	g, ok := s.tokens.redeem(start.Token)
	if !ok {
		refuse(voice.CodeInvalidToken, "The token is unknown, expired or already used", false)
		return
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		refuse(voice.CodeRateLimited, "Every session is in use", true)
		return
	}

	options := voice.Options{
		SessionID:   g.id,
		Language:    g.request.Language,
		Emotion:     g.request.Emotion,
		Metrics:     g.request.IncludeMetrics,
		MaxDuration: maxSession * time.Second,
	}
	if g.request.MaxSeconds != nil {
		options.MaxDuration = time.Duration(*g.request.MaxSeconds) * time.Second
	}
	id := start.ConversationID
	if id == "" {
		id = g.request.ConversationID
	}
	if id == "" {
		options.Conversation = s.conversations.Create(g.request.ExternalUserID)
	} else {
		options.Conversation = s.conversations.Get(id, g.request.ExternalUserID)
		options.Continuing = true
		if options.Conversation == nil {
			refuse(voice.CodeConversationNotFound, "No such conversation", false)
			return
		}
	}
	s.engine.Run(s.lifetime, conn, options)
}

// grant is a session that was created but not started yet.
type grant struct {
	id      string
	request sessionRequest
	expires time.Time
}

// tokens holds single-use session tokens.
type tokens struct {
	mu      sync.Mutex
	pending map[string]grant
}

func (t *tokens) issue(g grant) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	for token, old := range t.pending {
		if time.Now().After(old.expires) {
			delete(t.pending, token)
		}
	}
	token := voice.NewID("vst")
	t.pending[token] = g
	return token
}

func (t *tokens) redeem(token string) (grant, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	g, ok := t.pending[token]
	delete(t.pending, token)
	return g, ok && time.Now().Before(g.expires)
}

// sameSecret compares in constant time, whatever the lengths.
func sameSecret(a, b string) bool {
	x, y := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(x[:], y[:]) == 1
}

func respond(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func fail(w http.ResponseWriter, status int, code, message string) {
	respond(w, status, map[string]string{"code": code, "message": message})
}
