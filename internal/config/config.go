// Package config reads the server settings from the environment.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Config holds every setting. Only the three keys are required.
type Config struct {
	APIKey         string
	XAIKey         string
	DeepSeekKey    string
	Port           int
	PublicURL      *url.URL
	AllowedOrigins []string
	Language       string
	Voice          string
	// Greeting is nil for the built-in one and empty for none.
	Greeting    *string
	PersonaFile string
	MaxSessions int
}

// Load reads the environment and reports every problem at once.
func Load() (Config, error) {
	var errs []error
	required := func(name string) string {
		value := os.Getenv(name)
		if value == "" {
			errs = append(errs, fmt.Errorf("%s is required", name))
		}
		return value
	}
	number := func(name string, fallback, low, high int) int {
		raw := os.Getenv(name)
		if raw == "" {
			return fallback
		}
		value, err := strconv.Atoi(raw)
		if err != nil || value < low || value > high {
			errs = append(errs, fmt.Errorf("%s must be a number from %d to %d", name, low, high))
		}
		return value
	}

	c := Config{
		APIKey:      required("API_KEY"),
		XAIKey:      required("XAI_API_KEY"),
		DeepSeekKey: required("DEEPSEEK_API_KEY"),
		Port:        number("PORT", 8080, 1, 65535),
		Language:    get("DEFAULT_LANGUAGE", "vi"),
		Voice:       get("TTS_VOICE", "eve"),
		PersonaFile: os.Getenv("PERSONA_FILE"),
		MaxSessions: number("MAX_SESSIONS", 40, 1, 10_000),
	}
	if greeting, ok := os.LookupEnv("GREETING"); ok {
		c.Greeting = &greeting
	}
	if c.Language != "vi" && c.Language != "en" {
		errs = append(errs, errors.New("DEFAULT_LANGUAGE must be vi or en"))
	}
	public, err := url.Parse(get("PUBLIC_URL", fmt.Sprintf("http://localhost:%d", c.Port)))
	if err != nil || (public.Scheme != "http" && public.Scheme != "https") || public.Host == "" {
		errs = append(errs, errors.New("PUBLIC_URL must be an http(s) URL"))
	}
	c.PublicURL = public
	for origin := range strings.SplitSeq(get("ALLOWED_ORIGINS", "http://localhost:3040"), ",") {
		if origin = strings.TrimRight(strings.TrimSpace(origin), "/"); origin != "" {
			c.AllowedOrigins = append(c.AllowedOrigins, origin)
		}
	}
	return c, errors.Join(errs...)
}

// LoadDotEnv sets variables from a .env file, if there is one. Variables that
// are already set win.
func LoadDotEnv(path string) error {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		name, value, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if n := len(value); n >= 2 && (value[0] == '"' || value[0] == '\'') && value[n-1] == value[0] {
			value = value[1 : n-1]
		}
		if _, set := os.LookupEnv(name); !set {
			if err := os.Setenv(name, value); err != nil {
				return err
			}
		}
	}
	return lines.Err()
}

func get(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
