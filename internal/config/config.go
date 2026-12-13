package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	DBModeLocal = "local"
	DBModeNFS   = "nfs"
)

type Config struct {
	Directory    string    `yaml:"directory"`
	Library      string    `yaml:"library"`
	DatabaseMode string    `yaml:"database_mode"`
	Workers      int       `yaml:"workers"`
	Scan         Scan      `yaml:"scan"`
	HTTP         HTTP      `yaml:"http"`
	Art          Art       `yaml:"art"`
	Lyrics       Lyrics    `yaml:"lyrics"`
	Tidy         Tidy      `yaml:"tidy"`
	Split        Split     `yaml:"split"`
	Navidrome    Navidrome `yaml:"navidrome"`
	Watch        Watch     `yaml:"watch"`
}

type Watch struct {
	Interval time.Duration `yaml:"interval"`
	// Address for /healthz and POST /trigger, e.g. "127.0.0.1:8080"; empty disables.
	Listen string `yaml:"listen"`
	// Tidy settled new releases automatically. Off by default: it moves files.
	Tidy bool `yaml:"tidy"`
	// Art and lyrics also run this often without changes, for rechecks.
	Maintenance time.Duration `yaml:"maintenance"`
}

type Tidy struct {
	// Globs (relative path or base name) that lean never deletes.
	Keep        []string `yaml:"keep"`
	MaxReleases int      `yaml:"max_releases"`
	// Folders changed more recently than this are still being written and
	// are skipped until they settle.
	Settle time.Duration `yaml:"settle"`
	// Shell command run after files moved, with the moves as JSON on stdin.
	Hook string `yaml:"hook"`
}

type Split struct {
	// Where source rips go after a verified split; must be outside the library.
	Originals string `yaml:"originals"`
}

// Navidrome is optional. When set, tidy runs a scan right before and right
// after moving files so Navidrome re-links them and keeps their history.
type Navidrome struct {
	URL      string `yaml:"url"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
}

type Scan struct {
	Extensions []string `yaml:"extensions"`
	// Glob patterns matched against file and directory base names.
	Ignore []string `yaml:"ignore"`
	// Directories matching this regex are folded into their parent album.
	DiscFolder string `yaml:"disc_folder"`
	// Refuse to prune when more than this fraction of the library vanished.
	PruneMaxRatio float64 `yaml:"prune_max_ratio"`
}

// AudioExtSet returns the configured audio extensions normalized as lowercase
// dot-prefixed keys (e.g. ".flac").
func (s Scan) AudioExtSet() map[string]bool {
	out := make(map[string]bool, len(s.Extensions))
	for _, e := range s.Extensions {
		e = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(e), "."))
		if e != "" {
			out["."+e] = true
		}
	}
	return out
}

// Ignored reports whether a file or directory base name matches any ignore glob.
func (s Scan) Ignored(name string) bool {
	for _, p := range s.Ignore {
		if ok, _ := path.Match(p, name); ok {
			return true
		}
	}
	return false
}

// IsImageExt reports whether ext (case-insensitive, dot-prefixed) is a
// supported cover image extension.
func IsImageExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".jpg", ".jpeg", ".png", ".webp", ".gif":
		return true
	}
	return false
}

type Limit struct {
	Rate        float64 `yaml:"rate"`
	Burst       int     `yaml:"burst"`
	Concurrency int     `yaml:"concurrency"`
}

type HTTP struct {
	UserAgent string           `yaml:"user_agent"`
	Timeout   time.Duration    `yaml:"timeout"`
	Retries   int              `yaml:"retries"`
	Global    Limit            `yaml:"global"`
	Providers map[string]Limit `yaml:"providers"`
}

type Art struct {
	Sources []string `yaml:"sources"`
	// Output file written into the album directory.
	Filename string `yaml:"filename"`
	// Sidecar base names that already count as album art (case-insensitive).
	Names []string `yaml:"names"`
	// Local images the filesystem source may adopt (regex on base name).
	LocalPattern string  `yaml:"local_pattern"`
	MaxWidth     int     `yaml:"max_width"`
	MinWidth     int     `yaml:"min_width"`
	Quality      int     `yaml:"quality"`
	SkipEmbedded bool    `yaml:"skip_embedded"`
	RecheckDays  int     `yaml:"recheck_days"`
	Similarity   float64 `yaml:"similarity"`
	LastFMKey    string  `yaml:"lastfm_key"`
	FanartKey    string  `yaml:"fanarttv_key"`
}

// CoverStem returns the lowercase stem of Filename (e.g. "cover" for "cover.jpg").
func (a Art) CoverStem() string {
	name := a.Filename
	if name == "" {
		name = "cover.jpg"
	}
	return strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name)))
}

type Lyrics struct {
	// Write plain lyrics to .lrc when no synced version exists.
	Plain bool `yaml:"plain"`
	// Skip tracks with embedded lyrics: "synced", "any" or "none".
	SkipEmbedded string  `yaml:"skip_embedded"`
	RecheckDays  int     `yaml:"recheck_days"`
	Tolerance    int     `yaml:"duration_tolerance"`
	Similarity   float64 `yaml:"similarity"`
}

func Default() *Config {
	return &Config{
		Library:      filepath.Join(dataHome(), "sleeve", "sleeve.db"),
		DatabaseMode: DBModeLocal,
		Workers:      runtime.NumCPU(),
		Scan: Scan{
			Extensions:    []string{"mp3", "flac", "m4a", "mp4", "m4b", "aac", "alac", "ogg", "oga", "opus", "wav", "aif", "aiff", "wma", "ape", "wv", "mpc", "dsf", "dff"},
			Ignore:        []string{".*", "@eaDir", "#recycle", "lost+found"},
			DiscFolder:    `(?i)^(cd|dis[ck]|side)[\s._#-]*\d+\b`,
			PruneMaxRatio: 0.5,
		},
		HTTP: HTTP{
			UserAgent: "sleeve/{version} ( https://github.com/nizarcan/sleeve )",
			Timeout:   30 * time.Second,
			Retries:   3,
			Global:    Limit{Rate: 20, Burst: 5, Concurrency: 8},
			// Documented limits, with headroom; all clients share the home IP.
			Providers: map[string]Limit{
				"lrclib":          {Rate: 1.25, Burst: 5, Concurrency: 1}, // ~90/min per IP, burst ~28 (measured)
				"musicbrainz":     {Rate: 0.9, Burst: 1, Concurrency: 1},  // 1/s per IP
				"coverartarchive": {Rate: 2, Burst: 2},                    // no published limit
				"deezer":          {Rate: 5, Burst: 5},                    // 50 per 5s
				"itunes":          {Rate: 0.3, Burst: 1, Concurrency: 1},  // ~20/min
				"lastfm":          {Rate: 2, Burst: 2},                    // 5/s averaged over 5 min
				"fanarttv":        {Rate: 2, Burst: 2},
				"url":             {Rate: 1, Burst: 1},
			},
		},
		Art: Art{
			Sources:      []string{"filesystem", "coverartarchive", "musicbrainz", "deezer", "itunes", "fanarttv", "lastfm"},
			Filename:     "cover.jpg",
			Names:        []string{"cover", "folder", "front"},
			LocalPattern: `(?i)\b(cover|front|folder|album|art)\b`,
			MaxWidth:     1200,
			MinWidth:     300,
			Quality:      90,
			SkipEmbedded: true,
			RecheckDays:  7,
			Similarity:   0.9,
		},
		Tidy:  Tidy{MaxReleases: 40, Settle: 2 * time.Minute},
		Watch: Watch{Interval: time.Minute, Maintenance: time.Hour},
		Lyrics: Lyrics{
			Plain:        true,
			SkipEmbedded: "synced",
			RecheckDays:  7,
			Tolerance:    2,
			Similarity:   0.85,
		},
	}
}

func dataHome() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return d
	}
	if h, err := os.UserHomeDir(); err == nil {
		return filepath.Join(h, ".local", "share")
	}
	return "."
}

// DefaultPath is the config file used when none is given, if it exists.
func DefaultPath() string {
	d := os.Getenv("XDG_CONFIG_HOME")
	if d == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		d = filepath.Join(h, ".config")
	}
	return filepath.Join(d, "sleeve", "config.yaml")
}

var (
	bracedEnvRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
	wholeEnvRe  = regexp.MustCompile(`^\$([A-Za-z_][A-Za-z0-9_]*)$`)
)

// expandField expands ${VAR} references (and a whole-value $VAR) without
// touching literal '$' characters elsewhere (e.g. inside passwords).
func expandField(s string) string {
	if m := wholeEnvRe.FindStringSubmatch(s); m != nil {
		return os.Getenv(m[1])
	}
	return bracedEnvRe.ReplaceAllStringFunc(s, func(tok string) string {
		return os.Getenv(tok[2 : len(tok)-1])
	})
}

// Load reads path (or DefaultPath when it exists) over the defaults, then
// applies SLEEVE_* environment overrides and validates the result.
func Load(path string) (*Config, error) {
	cfg := Default()
	if path == "" {
		if p := DefaultPath(); p != "" {
			if _, err := os.Stat(p); err == nil {
				path = p
			}
		}
	}
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		dec.KnownFields(true)
		if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}

	for _, f := range []*string{
		&cfg.Directory, &cfg.Library, &cfg.Split.Originals,
		&cfg.Navidrome.URL, &cfg.Navidrome.User, &cfg.Navidrome.Password,
		&cfg.Art.LastFMKey, &cfg.Art.FanartKey,
	} {
		*f = expandField(*f)
	}

	if v := os.Getenv("SLEEVE_DIRECTORY"); v != "" {
		cfg.Directory = v
	}
	if v := os.Getenv("SLEEVE_LIBRARY"); v != "" {
		cfg.Library = v
	}
	if v := os.Getenv("SLEEVE_DATABASE_MODE"); v != "" {
		cfg.DatabaseMode = v
	}
	if cfg.Workers < 1 {
		cfg.Workers = 1
	}
	if cfg.Art.LastFMKey == "" {
		cfg.Art.LastFMKey = os.Getenv("SLEEVE_LASTFM_KEY")
	}
	if cfg.Navidrome.Password == "" {
		cfg.Navidrome.Password = os.Getenv("SLEEVE_NAVIDROME_PASSWORD")
	}
	if cfg.Art.FanartKey == "" {
		cfg.Art.FanartKey = os.Getenv("SLEEVE_FANARTTV_KEY")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate checks that every configuration value is well-formed.
func (c *Config) Validate() error {
	if c.Directory == "" {
		return errors.New("no music directory: set directory in the config or SLEEVE_DIRECTORY")
	}
	if c.DatabaseMode == "" {
		c.DatabaseMode = DBModeLocal
	}
	switch c.DatabaseMode {
	case DBModeLocal, DBModeNFS:
	default:
		return fmt.Errorf("database_mode: want %q or %q, got %q", DBModeLocal, DBModeNFS, c.DatabaseMode)
	}
	if _, err := regexp.Compile(c.Scan.DiscFolder); err != nil {
		return fmt.Errorf("scan.disc_folder: %w", err)
	}
	for _, g := range c.Scan.Ignore {
		if _, err := path.Match(g, ""); err != nil {
			return fmt.Errorf("scan.ignore %q: %w", g, err)
		}
	}
	if c.Scan.PruneMaxRatio < 0 || c.Scan.PruneMaxRatio > 1 {
		return fmt.Errorf("scan.prune_max_ratio: must be between 0 and 1, got %v", c.Scan.PruneMaxRatio)
	}
	if _, err := regexp.Compile(c.Art.LocalPattern); err != nil {
		return fmt.Errorf("art.local_pattern: %w", err)
	}
	if c.Art.Quality < 1 || c.Art.Quality > 100 {
		return fmt.Errorf("art.quality: must be between 1 and 100, got %d", c.Art.Quality)
	}
	if c.Art.MinWidth < 0 || c.Art.MaxWidth < 0 {
		return errors.New("art.min_width and art.max_width must be non-negative")
	}
	if c.Art.MaxWidth > 0 && c.Art.MinWidth > c.Art.MaxWidth {
		return fmt.Errorf("art.min_width (%d) exceeds art.max_width (%d)", c.Art.MinWidth, c.Art.MaxWidth)
	}
	if c.Art.Similarity < 0 || c.Art.Similarity > 1 {
		return fmt.Errorf("art.similarity: must be between 0 and 1, got %v", c.Art.Similarity)
	}
	if c.Art.RecheckDays < 0 {
		return fmt.Errorf("art.recheck_days: must be non-negative, got %d", c.Art.RecheckDays)
	}
	switch c.Lyrics.SkipEmbedded {
	case "synced", "any", "none":
	default:
		return fmt.Errorf("lyrics.skip_embedded: want synced, any or none, got %q", c.Lyrics.SkipEmbedded)
	}
	if c.Lyrics.Similarity < 0 || c.Lyrics.Similarity > 1 {
		return fmt.Errorf("lyrics.similarity: must be between 0 and 1, got %v", c.Lyrics.Similarity)
	}
	if c.Lyrics.Tolerance < 0 {
		return fmt.Errorf("lyrics.duration_tolerance: must be non-negative, got %d", c.Lyrics.Tolerance)
	}
	if c.Lyrics.RecheckDays < 0 {
		return fmt.Errorf("lyrics.recheck_days: must be non-negative, got %d", c.Lyrics.RecheckDays)
	}
	if c.Tidy.MaxReleases < 0 {
		return fmt.Errorf("tidy.max_releases: must be non-negative, got %d", c.Tidy.MaxReleases)
	}
	if c.Tidy.Settle < 0 {
		return fmt.Errorf("tidy.settle: must be non-negative, got %s", c.Tidy.Settle)
	}
	for _, g := range c.Tidy.Keep {
		if _, err := path.Match(g, ""); err != nil {
			return fmt.Errorf("tidy.keep %q: %w", g, err)
		}
	}
	if c.Watch.Interval <= 0 {
		return fmt.Errorf("watch.interval: must be positive, got %s", c.Watch.Interval)
	}
	if c.Watch.Maintenance < 0 {
		return fmt.Errorf("watch.maintenance: must be non-negative, got %s", c.Watch.Maintenance)
	}
	return nil
}
