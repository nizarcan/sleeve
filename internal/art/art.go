package art

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/nizarcan/sleeve/internal/config"
	"github.com/nizarcan/sleeve/internal/fsutil"
	"github.com/nizarcan/sleeve/internal/httpx"
	"github.com/nizarcan/sleeve/internal/library"
	"github.com/nizarcan/sleeve/internal/progress"
	"github.com/nizarcan/sleeve/internal/worker"
)

const (
	StatusPresent  = "present"
	StatusEmbedded = "embedded"
	StatusMixed    = "mixed"
	StatusUntagged = "untagged"
	StatusFound    = "found"
	StatusNotFound = "notfound"
	StatusError    = "error"
	StatusCached   = "cached"
)

type Options struct {
	DryRun  bool
	Recheck bool
	// URL is a manual override stored on the album and tried first.
	URL string
}

type Result struct {
	Albums, Present, Embedded, Mixed, Untagged, Cached, Found, NotFound, Errors int
}

// Attempted counts albums that needed a lookup.
func (r Result) Attempted() int { return r.Found + r.NotFound + r.Errors }

func (r Result) String() string {
	return fmt.Sprintf("albums=%d present=%d embedded=%d found=%d notfound=%d cached=%d mixed=%d untagged=%d errors=%d",
		r.Albums, r.Present, r.Embedded, r.Found, r.NotFound, r.Cached, r.Mixed, r.Untagged, r.Errors)
}

type Fetcher struct {
	cfg       config.Art
	root      string
	http      *httpx.Client
	db        *library.DB
	local     *regexp.Regexp
	names     map[string]bool
	Endpoints Endpoints
	Logger    *slog.Logger
}

func New(cfg *config.Config, h *httpx.Client, db *library.DB) (*Fetcher, error) {
	local, err := regexp.Compile(cfg.Art.LocalPattern)
	if err != nil {
		return nil, fmt.Errorf("art.local_pattern: %w", err)
	}
	for _, s := range cfg.Art.Sources {
		if sources[s] == nil {
			return nil, fmt.Errorf("art.sources: unknown source %q", s)
		}
	}
	names := map[string]bool{}
	for _, n := range cfg.Art.Names {
		names[strings.ToLower(n)] = true
	}
	names[cfg.Art.CoverStem()] = true
	return &Fetcher{
		cfg:       cfg.Art,
		root:      cfg.Directory,
		http:      h,
		db:        db,
		local:     local,
		names:     names,
		Endpoints: DefaultEndpoints(),
		Logger:    slog.Default(),
	}, nil
}

func (f *Fetcher) endpoints() Endpoints { return f.Endpoints.withDefaults() }

func (f *Fetcher) log() *slog.Logger {
	if f.Logger != nil {
		return f.Logger
	}
	return slog.Default()
}

// HasSidecar reports whether dir already holds an image a player will use.
func (f *Fetcher) HasSidecar(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	return f.hasSidecarIn(entries)
}

func (f *Fetcher) hasSidecarIn(entries []fs.DirEntry) bool {
	for _, e := range entries {
		ext := filepath.Ext(e.Name())
		if !e.IsDir() && config.IsImageExt(ext) && f.names[strings.ToLower(strings.TrimSuffix(e.Name(), ext))] {
			return true
		}
	}
	return false
}

func (f *Fetcher) Run(ctx context.Context, albums []*library.Album, opt Options, workers int) Result {
	var (
		mu  sync.Mutex
		res Result
	)
	w := f.db.Writer()
	prog := progress.StartWith("art", len(albums), func() string {
		mu.Lock()
		defer mu.Unlock()
		return res.String()
	}, progress.Options{Logger: f.log()})
	defer prog.Stop()

	worker.ForEach(ctx, workers, albums, func(a *library.Album) {
		status := f.album(ctx, w, a, opt)
		mu.Lock()
		res.Albums++
		switch status {
		case StatusPresent:
			res.Present++
		case StatusEmbedded:
			res.Embedded++
		case StatusMixed:
			res.Mixed++
		case StatusUntagged:
			res.Untagged++
		case StatusFound:
			res.Found++
		case StatusNotFound:
			res.NotFound++
		case StatusCached:
			res.Cached++
		default:
			res.Errors++
		}
		mu.Unlock()
		prog.Add()
	})
	if err := w.Flush(); err != nil {
		f.log().Error("art state", "err", err)
		res.Errors++
	}
	return res
}

func (f *Fetcher) album(ctx context.Context, w *library.Writer, a *library.Album, opt Options) string {
	dir := filepath.Join(f.root, filepath.FromSlash(a.Dir))
	prev := a.State
	next := prev
	if opt.URL != "" {
		next.ArtURL = opt.URL
	}
	status, source := f.resolve(ctx, a, dir, next, opt)
	if status == StatusCached || opt.DryRun {
		return status
	}
	if status == StatusPresent && prev.ArtStatus == StatusFound {
		// Keep which source supplied the cover we wrote.
		return status
	}
	if status == StatusPresent && opt.URL != "" {
		// Don't persist an unused manual URL when a sidecar already exists.
		next.ArtURL = prev.ArtURL
	}
	next.ArtStatus = status
	if source != "" {
		next.ArtSource = source
	}
	if status == StatusFound || status == StatusNotFound {
		next.ArtChecked = time.Now().Unix()
	}
	if next != prev {
		if err := w.SetAlbumState(a.Dir, a.Key, next); err != nil {
			f.log().Error("art state", "album", a.Dir, "err", err)
		}
	}
	return status
}

func (f *Fetcher) resolve(ctx context.Context, a *library.Album, dir string, state library.AlbumState, opt Options) (status, source string) {
	entries, _ := os.ReadDir(dir)
	if f.hasSidecarIn(entries) {
		return StatusPresent, ""
	}
	if opt.URL == "" && f.cfg.SkipEmbedded && a.HasEmbeddedArt() {
		return StatusEmbedded, ""
	}
	if a.Mixed {
		f.log().Debug("art skip: folder holds several albums", "dir", a.Dir)
		return StatusMixed, ""
	}
	if state.ArtURL == "" && !opt.Recheck && state.ArtStatus == StatusNotFound &&
		time.Since(time.Unix(state.ArtChecked, 0)) < time.Duration(f.cfg.RecheckDays)*24*time.Hour {
		return StatusCached, ""
	}

	tried := map[string]bool{}
	failed := false
	tryAll := func(cands []candidate) (string, string, bool) {
		for _, c := range cands {
			key := c.url + "\x00" + c.path
			if tried[key] {
				continue
			}
			tried[key] = true
			st, err := f.try(ctx, a, dir, c, opt)
			if err != nil {
				if ctx.Err() != nil {
					return StatusError, "", true
				}
				if isTransientCandidateErr(c, err) {
					failed = true
					f.log().Warn("art download", "album", a.Dir, "source", c.source, "err", err)
				} else {
					f.log().Debug("art candidate", "album", a.Dir, "source", c.source, "err", err)
				}
				continue
			}
			if st == StatusFound {
				return StatusFound, c.source, true
			}
			if st == StatusPresent {
				return StatusPresent, "", true
			}
		}
		return "", "", false
	}

	if state.ArtURL != "" {
		if st, src, done := tryAll([]candidate{{source: "url", provider: "url", url: state.ArtURL}}); done {
			return st, src
		}
	}
	for _, name := range f.cfg.Sources {
		if a.Name == "" && name != "filesystem" && name != "coverartarchive" {
			continue
		}
		cands, err := sources[name](ctx, f, a, dir, entries)
		if err != nil {
			if ctx.Err() != nil {
				return StatusError, ""
			}
			failed = true
			f.log().Warn("art source", "source", name, "album", a.Dir, "err", err)
			continue
		}
		if st, src, done := tryAll(cands); done {
			return st, src
		}
	}
	if a.Name == "" && len(tried) == 0 {
		return StatusUntagged, ""
	}
	if failed {
		// A provider or download outage is not evidence that no art exists; retry next run.
		return StatusError, ""
	}
	f.log().Info("art not found", "album", label(a))
	return StatusNotFound, ""
}

// isTransientCandidateErr reports whether a candidate fetch error indicates a
// provider/network/filesystem failure rather than a missing or unsuitable image.
func isTransientCandidateErr(c candidate, err error) bool {
	if errors.Is(err, ErrInvalidImage) {
		return false
	}
	if c.path != "" {
		return !errors.Is(err, os.ErrNotExist)
	}
	// Remote 404/410 means no image at that URL; 5xx/429/network/circuit errors are outages.
	if httpx.IsStatus(err, http.StatusNotFound) || httpx.IsStatus(err, http.StatusGone) {
		return false
	}
	return true
}

func (f *Fetcher) try(ctx context.Context, a *library.Album, dir string, c candidate, opt Options) (string, error) {
	var data []byte
	if c.path != "" {
		fh, err := os.Open(c.path)
		if err != nil {
			return "", err
		}
		data, err = io.ReadAll(io.LimitReader(fh, 32<<20))
		fh.Close()
		if err != nil {
			return "", err
		}
	} else {
		resp, err := f.http.Get(ctx, c.provider, c.url)
		if err != nil {
			return "", err
		}
		if resp.Status != http.StatusOK {
			return "", &httpx.StatusError{URL: c.url, Status: resp.Status}
		}
		data = resp.Body
	}
	out, width, err := Prepare(data, f.cfg.MaxWidth, f.cfg.MinWidth, f.cfg.Quality)
	if err != nil {
		return "", err
	}
	from := c.url + c.path
	if opt.DryRun {
		f.log().Info("art would write", "album", label(a), "source", c.source, "from", from, "width", width)
		return StatusFound, nil
	}
	if err := fsutil.WriteNew(filepath.Join(dir, f.cfg.Filename), out, 0o644); err != nil {
		if errors.Is(err, fsutil.ErrExists) {
			return StatusPresent, nil
		}
		return "", err
	}
	f.log().Info("art found", "album", label(a), "source", c.source, "from", from, "width", width)
	return StatusFound, nil
}

func label(a *library.Album) string {
	if a.Name == "" {
		return a.Dir
	}
	return a.AlbumArtist + " - " + a.Name
}
