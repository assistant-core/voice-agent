package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoad(t *testing.T) {
	for _, name := range []string{"API_KEY", "XAI_API_KEY", "DEEPSEEK_API_KEY", "PORT", "PUBLIC_URL", "ALLOWED_ORIGINS", "DEFAULT_LANGUAGE", "MAX_SESSIONS"} {
		t.Setenv(name, "")
	}
	t.Setenv("PORT", "many")
	_, err := Load()
	for _, want := range []string{"API_KEY is required", "XAI_API_KEY", "DEEPSEEK_API_KEY", "PORT"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v does not mention %s", err, want)
		}
	}

	file := filepath.Join(t.TempDir(), ".env")
	_ = os.WriteFile(file, []byte("# comment\nTEST_QUOTED=\"a b\"\nAPI_KEY=file\n"), 0o600)
	t.Setenv("API_KEY", "real")
	t.Setenv("XAI_API_KEY", "x")
	t.Setenv("DEEPSEEK_API_KEY", "d")
	t.Setenv("PORT", "9000")
	t.Setenv("ALLOWED_ORIGINS", "https://a.example/, https://b.example")
	if err := LoadDotEnv(file); err != nil {
		t.Fatal(err)
	}
	defer os.Unsetenv("TEST_QUOTED")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.APIKey != "real" || os.Getenv("TEST_QUOTED") != "a b" {
		t.Errorf("key %q, quoted %q", c.APIKey, os.Getenv("TEST_QUOTED"))
	}
	if c.PublicURL.String() != "http://localhost:9000" || strings.Join(c.AllowedOrigins, " ") != "https://a.example https://b.example" {
		t.Errorf("url %s, origins %v", c.PublicURL, c.AllowedOrigins)
	}
}
