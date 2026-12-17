// Command character-server is the voice backend of character-web and
// character-ios: voice activity detection, xAI speech recognition, a DeepSeek
// chat model and xAI speech, behind the /v1/voice protocol.
package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/zserge/govad"

	"github.com/assistant-core/character-server/internal/api"
	"github.com/assistant-core/character-server/internal/config"
	"github.com/assistant-core/character-server/internal/deepseek"
	"github.com/assistant-core/character-server/internal/voice"
	"github.com/assistant-core/character-server/internal/xai"
)

//go:embed persona.md
var defaultPersona string

var greetings = map[string]string{
	"vi": "🙂 Chào bạn, mình là Mochi đây! Hôm nay của bạn thế nào?",
	"en": "🙂 Hi, I'm Mochi! How is your day going?",
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	if err := config.LoadDotEnv(".env"); err != nil {
		return err
	}
	c, err := config.Load()
	if err != nil {
		return err
	}
	persona := defaultPersona
	if c.PersonaFile != "" {
		data, err := os.ReadFile(c.PersonaFile)
		if err != nil {
			return fmt.Errorf("PERSONA_FILE: %w", err)
		}
		persona = string(data)
	}

	engine := &voice.Engine{
		XAI:     xai.Client{APIKey: c.XAIKey, URL: xai.DefaultURL},
		Chat:    deepseek.New(c.DeepSeekKey, deepseek.DefaultURL),
		Voice:   c.Voice,
		Persona: persona,
		Greeting: func(language string) string {
			if c.Greeting != nil {
				return *c.Greeting
			}
			return greetings[language]
		},
		NewVAD: func() (func([]float32) float32, error) {
			vad, err := govad.New()
			if err != nil {
				return nil, err
			}
			return vad.Process, nil
		},
		Limits: voice.DefaultLimits,
	}

	stop, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	server := api.New(stop, api.Config{
		APIKey: c.APIKey, PublicURL: c.PublicURL, AllowedOrigins: c.AllowedOrigins,
		Language: c.Language, MaxSessions: c.MaxSessions,
	}, engine)
	listener := &http.Server{
		Addr:              fmt.Sprintf(":%d", c.Port),
		Handler:           server.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	failed := make(chan error, 1)
	go func() { failed <- listener.ListenAndServe() }()
	slog.Info("listening", "port", c.Port, "public_url", c.PublicURL.String())

	select {
	case err := <-failed:
		return err
	case <-stop.Done():
	}
	// Open calls end with "going away"; give them a moment to say so.
	grace, done := context.WithTimeout(context.Background(), 10*time.Second)
	defer done()
	if err := listener.Shutdown(grace); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	ended := make(chan struct{})
	go func() { server.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-grace.Done():
	}
	return nil
}
