package art

import (
	"context"
	"errors"
	"fmt"
	"io"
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
)

const (
	StatusPresent  = "present"
	StatusEmbedded = "embedded"
	StatusMixed    = "mixed"
	StatusUntagged = "untagged"
	StatusFound    = "found"
	StatusNotFound = "notfound"
	StatusError    = "error"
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
	cfg   config.Art
	root  string
	http  *httpx.Client
	db    *library.DB
	local *regexp.Regexp
	names map[string]bool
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
	names[strings.ToLower(strings.TrimSuffix(cfg.Art.Filename, filepath.Ext(cfg.Art.Filename)))] = true
	return &Fetcher{cfg: cfg.Art, root: cfg.Directory, http: h, db: db, local: local, names: names}, nil
}

// HasSidecar reports whether dir already holds an image a player will use.
func (f *Fetcher) HasSidecar(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		ext := filepath.Ext(e.Name())
		if !e.IsDir() && imageExt[strings.ToLower(ext)] && f.names[strings.ToLower(strings.TrimSuffix(e.Name(), ext))] {
			return true
		}
	}
	return false
}

func (f *Fetcher) Run(ctx context.Context, albums []*library.Album, opt Options, workers int) Result {
	var (
		mu  sync.Mutex
		res Result
		wg  sync.WaitGroup
	)
	w := f.db.Writer()
	prog := progress.Start("art", len(albums), func() string {
		mu.Lock()
		defer mu.Unlock()
		return res.String()
	})
	defer prog.Stop()
	jobs := make(chan *library.Album)
	for range max(workers, 1) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for a := range jobs {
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
				case "cached":
					res.Cached++
				default:
					res.Errors++
				}
				mu.Unlock()
				prog.Add()
			}
		}()
	}
feed:
	for _, a := range albums {
		select {
		case jobs <- a:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	if err := w.Flush(); err != nil {
		slog.Error("art state", "err", err)
		res.Errors++
	}
	return res
}

func (f *Fetcher) album(ctx context.Context, w *library.Writer, a *library.Album, opt Options) string {
	dir := filepath.Join(f.root, filepath.FromSlash(a.Dir))
	if opt.URL != "" {
		a.State.ArtURL = opt.URL
	}
	status := f.resolve(ctx, a, dir, opt)
	if status == "cached" || opt.DryRun {
		return status
	}
	prev := a.State
	if status == StatusPresent && prev.ArtStatus == StatusFound {
		// Keep which source supplied the cover we wrote.
		return status
	}
	a.State.ArtStatus = status
	if status == StatusFound || status == StatusNotFound {
		a.State.ArtChecked = time.Now().Unix()
	}
	if a.State != prev {
		if err := w.SetAlbumState(a.Dir, a.Key, a.State); err != nil {
			slog.Error("art state", "album", a.Dir, "err", err)
		}
	}
	return status
}

func (f *Fetcher) resolve(ctx context.Context, a *library.Album, dir string, opt Options) string {
	if f.HasSidecar(dir) {
		return StatusPresent
	}
	if f.cfg.SkipEmbedded && a.HasEmbeddedArt() {
		return StatusEmbedded
	}
	if a.Mixed {
		slog.Debug("art skip: folder holds several albums", "dir", a.Dir)
		return StatusMixed
	}
	if a.State.ArtURL == "" && !opt.Recheck && a.State.ArtStatus == StatusNotFound &&
		time.Since(time.Unix(a.State.ArtChecked, 0)) < time.Duration(f.cfg.RecheckDays)*24*time.Hour {
		return "cached"
	}

	var cands []candidate
	if a.State.ArtURL != "" {
		cands = append(cands, candidate{source: "url", provider: "url", url: a.State.ArtURL})
	}
	failed := false
	tried := map[string]bool{}
	for i := 0; ; i++ {
		for _, c := range cands {
			key := c.url + c.path
			if tried[key] {
				continue
			}
			tried[key] = true
			ok, err := f.try(ctx, a, dir, c, opt)
			if err != nil {
				if ctx.Err() != nil {
					return StatusError
				}
				slog.Debug("art candidate", "album", a.Dir, "source", c.source, "err", err)
			}
			if ok {
				a.State.ArtSource = c.source
				return StatusFound
			}
		}
		if i >= len(f.cfg.Sources) {
			break
		}
		name := f.cfg.Sources[i]
		if a.Name == "" && name != "filesystem" && name != "coverartarchive" {
			continue
		}
		var err error
		cands, err = sources[name](ctx, f, a, dir)
		if err != nil {
			if ctx.Err() != nil {
				return StatusError
			}
			failed = true
			slog.Warn("art source", "source", name, "album", a.Dir, "err", err)
		}
	}
	if a.Name == "" && len(tried) == 0 {
		return StatusUntagged
	}
	if failed {
		// A provider error is not evidence that no art exists; retry next run.
		return StatusError
	}
	slog.Info("art not found", "album", label(a))
	return StatusNotFound
}

func (f *Fetcher) try(ctx context.Context, a *library.Album, dir string, c candidate, opt Options) (bool, error) {
	var data []byte
	if c.path != "" {
		fh, err := os.Open(c.path)
		if err != nil {
			return false, err
		}
		data, err = io.ReadAll(io.LimitReader(fh, 32<<20))
		fh.Close()
		if err != nil {
			return false, err
		}
	} else {
		resp, err := f.http.Get(ctx, c.provider, c.url)
		if err != nil {
			return false, err
		}
		if resp.Status != http.StatusOK {
			return false, &httpx.StatusError{URL: c.url, Status: resp.Status}
		}
		data = resp.Body
	}
	out, width, err := Prepare(data, f.cfg.MaxWidth, f.cfg.MinWidth, f.cfg.Quality)
	if err != nil {
		return false, err
	}
	from := c.url + c.path
	if opt.DryRun {
		slog.Info("art would write", "album", label(a), "source", c.source, "from", from, "width", width)
		return true, nil
	}
	if err := fsutil.WriteNew(filepath.Join(dir, f.cfg.Filename), out, 0o644); err != nil {
		if errors.Is(err, fsutil.ErrExists) {
			return true, nil
		}
		return false, err
	}
	slog.Info("art found", "album", label(a), "source", c.source, "from", from, "width", width)
	return true, nil
}

func label(a *library.Album) string {
	if a.Name == "" {
		return a.Dir
	}
	return a.AlbumArtist + " - " + a.Name
}
