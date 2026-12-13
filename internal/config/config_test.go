package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadPreservesHookAndRegexAndExpandsSecrets(t *testing.T) {
	t.Setenv("SLEEVE_DIRECTORY", "")
	t.Setenv("SLEEVE_LIBRARY", "")
	t.Setenv("SLEEVE_LASTFM_KEY", "")
	t.Setenv("SLEEVE_FANARTTV_KEY", "")
	t.Setenv("SLEEVE_NAVIDROME_PASSWORD", "")
	t.Setenv("SLEEVE_DATABASE_MODE", "")
	t.Setenv("TEST_API_KEY", "secret-key-123")
	t.Setenv("TEST_MUSIC_DIR", "/mnt/music")

	p := writeFile(t, `
directory: ${TEST_MUSIC_DIR}
database_mode: nfs
art:
  local_pattern: '(?i)^cover$'
  lastfm_key: $TEST_API_KEY
navidrome:
  password: 'p$ssword'
tidy:
  hook: 'echo "$HOME" "$SLEEVE_DIRECTORY"'
`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Directory != "/mnt/music" {
		t.Errorf("Directory = %q", cfg.Directory)
	}
	if cfg.DatabaseMode != DBModeNFS {
		t.Errorf("DatabaseMode = %q", cfg.DatabaseMode)
	}
	if cfg.Art.LocalPattern != `(?i)^cover$` {
		t.Errorf("LocalPattern corrupted: %q", cfg.Art.LocalPattern)
	}
	if cfg.Art.LastFMKey != "secret-key-123" {
		t.Errorf("LastFMKey = %q", cfg.Art.LastFMKey)
	}
	if cfg.Navidrome.Password != `p$ssword` {
		t.Errorf("Password corrupted: %q", cfg.Navidrome.Password)
	}
	if cfg.Tidy.Hook != `echo "$HOME" "$SLEEVE_DIRECTORY"` {
		t.Errorf("Hook corrupted: %q", cfg.Tidy.Hook)
	}
}

func TestLoadRejectsUnknownFields(t *testing.T) {
	t.Setenv("SLEEVE_DIRECTORY", "/music")
	p := writeFile(t, "navidrome:\n  username: admin\n")
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "username") {
		t.Fatalf("expected unknown field error, got %v", err)
	}
}

func TestValidateErrors(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*Config)
	}{
		{"no dir", func(c *Config) { c.Directory = "" }},
		{"bad db mode", func(c *Config) { c.DatabaseMode = "wal" }},
		{"bad quality low", func(c *Config) { c.Art.Quality = 0 }},
		{"bad quality high", func(c *Config) { c.Art.Quality = 101 }},
		{"min > max width", func(c *Config) { c.Art.MinWidth = 2000; c.Art.MaxWidth = 1000 }},
		{"bad art sim", func(c *Config) { c.Art.Similarity = 1.5 }},
		{"bad lyrics skip", func(c *Config) { c.Lyrics.SkipEmbedded = "maybe" }},
		{"bad prune ratio", func(c *Config) { c.Scan.PruneMaxRatio = -0.1 }},
		{"bad ignore glob", func(c *Config) { c.Scan.Ignore = []string{"["} }},
		{"bad keep glob", func(c *Config) { c.Tidy.Keep = []string{"["} }},
		{"bad disc regex", func(c *Config) { c.Scan.DiscFolder = "(" }},
		{"bad local regex", func(c *Config) { c.Art.LocalPattern = "(" }},
		{"bad watch interval", func(c *Config) { c.Watch.Interval = 0 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			cfg.Directory = "/music"
			tc.mod(cfg)
			if err := cfg.Validate(); err == nil {
				t.Errorf("%s: expected validation error", tc.name)
			}
		})
	}
}

func TestAudioExtSetAndIgnored(t *testing.T) {
	sc := Default().Scan
	exts := sc.AudioExtSet()
	if !exts[".flac"] || !exts[".mp3"] || exts[".jpg"] {
		t.Errorf("unexpected ext set: %v", exts)
	}
	if !sc.Ignored(".DS_Store") || !sc.Ignored("@eaDir") || sc.Ignored("01.flac") {
		t.Error("Ignored mismatch")
	}
}
