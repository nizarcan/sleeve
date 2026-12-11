package lyrics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nizarcan/sleeve/internal/config"
	"github.com/nizarcan/sleeve/internal/fsutil"
	"github.com/nizarcan/sleeve/internal/httpx"
	"github.com/nizarcan/sleeve/internal/library"
	"github.com/nizarcan/sleeve/internal/progress"
	"github.com/nizarcan/sleeve/internal/text"
)

const (
	StatusPresent      = "present"
	StatusEmbedded     = "embedded"
	StatusSynced       = "synced"
	StatusPlain        = "plain"
	StatusInstrumental = "instrumental"
	StatusNotFound     = "notfound"
	StatusUntagged     = "untagged"
	StatusError        = "error"
	statusCached       = "cached"
)

var BaseURL = "https://lrclib.net/api"

type Options struct {
	DryRun  bool
	Recheck bool
}

type Result struct {
	Tracks, Present, Embedded, Synced, Plain, Instrumental, NotFound, Cached, Untagged, Errors int
}

// Attempted counts tracks that needed a lookup.
func (r Result) Attempted() int {
	return r.Synced + r.Plain + r.Instrumental + r.NotFound + r.Errors
}

func (r Result) String() string {
	return fmt.Sprintf("tracks=%d present=%d embedded=%d synced=%d plain=%d instrumental=%d notfound=%d cached=%d untagged=%d errors=%d",
		r.Tracks, r.Present, r.Embedded, r.Synced, r.Plain, r.Instrumental, r.NotFound, r.Cached, r.Untagged, r.Errors)
}

type Fetcher struct {
	cfg  config.Lyrics
	root string
	http *httpx.Client
	db   *library.DB
}

func New(cfg *config.Config, h *httpx.Client, db *library.DB) *Fetcher {
	return &Fetcher{cfg: cfg.Lyrics, root: cfg.Directory, http: h, db: db}
}

func (f *Fetcher) Run(ctx context.Context, items []*library.Item, opt Options, workers int) Result {
	var (
		mu  sync.Mutex
		res Result
		wg  sync.WaitGroup
	)
	w := f.db.Writer()
	total := 0
	for _, it := range items {
		if it.Error == "" {
			total++
		}
	}
	prog := progress.Start("lyrics", total, func() string {
		mu.Lock()
		defer mu.Unlock()
		return res.String()
	})
	defer prog.Stop()
	jobs := make(chan *library.Item)
	for range max(workers, 1) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range jobs {
				status := f.item(ctx, w, it, opt)
				mu.Lock()
				res.Tracks++
				switch status {
				case StatusPresent:
					res.Present++
				case StatusEmbedded:
					res.Embedded++
				case StatusSynced:
					res.Synced++
				case StatusPlain:
					res.Plain++
				case StatusInstrumental:
					res.Instrumental++
				case StatusNotFound:
					res.NotFound++
				case statusCached:
					res.Cached++
				case StatusUntagged:
					res.Untagged++
				default:
					res.Errors++
				}
				mu.Unlock()
				prog.Add()
			}
		}()
	}
feed:
	for _, it := range items {
		if it.Error != "" {
			continue
		}
		select {
		case jobs <- it:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	if err := w.Flush(); err != nil {
		slog.Error("lyrics state", "err", err)
		res.Errors++
	}
	return res
}

func LRCPath(root string, it *library.Item) string {
	p := filepath.Join(root, filepath.FromSlash(it.Path))
	return strings.TrimSuffix(p, filepath.Ext(p)) + ".lrc"
}

func (f *Fetcher) item(ctx context.Context, w *library.Writer, it *library.Item, opt Options) string {
	status := f.resolve(ctx, it, opt)
	if status == statusCached || opt.DryRun || unchanged(it.LyricsStatus, status) {
		return status
	}
	if err := w.SetLyrics(it.ID, status, time.Now()); err != nil {
		slog.Error("lyrics state", "path", it.Path, "err", err)
	}
	return status
}

// unchanged keeps how lyrics arrived (synced/plain) once the .lrc is present.
func unchanged(stored, status string) bool {
	switch status {
	case StatusPresent:
		return stored == StatusPresent || stored == StatusSynced || stored == StatusPlain
	case StatusEmbedded:
		return stored == StatusEmbedded
	}
	return false
}

func (f *Fetcher) resolve(ctx context.Context, it *library.Item, opt Options) string {
	lrc := LRCPath(f.root, it)
	if _, err := os.Stat(lrc); err == nil {
		return StatusPresent
	}
	if emb := it.Tag("LYRICS"); emb != "" {
		if f.cfg.SkipEmbedded == "any" || f.cfg.SkipEmbedded == "synced" && library.IsSynced(emb) {
			return StatusEmbedded
		}
	}
	if !opt.Recheck {
		switch it.LyricsStatus {
		case StatusInstrumental:
			return statusCached
		case StatusNotFound, StatusUntagged:
			if time.Since(time.Unix(it.LyricsChecked, 0)) < time.Duration(f.cfg.RecheckDays)*24*time.Hour {
				return statusCached
			}
		}
	}
	if it.Title() == "" || it.Artist() == "" || it.Length <= 0 {
		return StatusUntagged
	}

	rec, err := f.lookup(ctx, it)
	if err != nil {
		slog.Warn("lyrics", "track", label(it), "err", err)
		return StatusError
	}
	if rec == nil {
		slog.Debug("lyrics not found", "track", label(it))
		return StatusNotFound
	}
	if rec.Instrumental {
		return StatusInstrumental
	}
	body, status := rec.Synced, StatusSynced
	if strings.TrimSpace(body) == "" {
		if !f.cfg.Plain || strings.TrimSpace(rec.Plain) == "" {
			return StatusNotFound
		}
		body, status = rec.Plain, StatusPlain
	}
	if opt.DryRun {
		slog.Info("lyrics would write", "track", label(it), "kind", status)
		return status
	}
	if err := fsutil.WriteNew(lrc, []byte(body), 0o644); err != nil && !errors.Is(err, fsutil.ErrExists) {
		slog.Warn("lyrics write", "path", lrc, "err", err)
		return StatusError
	}
	slog.Info("lyrics", "track", label(it), "kind", status)
	return status
}

type record struct {
	ID           int64   `json:"id"`
	Track        string  `json:"trackName"`
	Artist       string  `json:"artistName"`
	Album        string  `json:"albumName"`
	Duration     float64 `json:"duration"`
	Instrumental bool    `json:"instrumental"`
	Plain        string  `json:"plainLyrics"`
	Synced       string  `json:"syncedLyrics"`
}

// lookup tries an exact match with the track artist, then the album artist,
// then a search filtered by duration and similarity. nil means not found.
func (f *Fetcher) lookup(ctx context.Context, it *library.Item) (*record, error) {
	dur := int(math.Round(it.Length.Seconds()))
	fix := func(s string) string { r, _ := text.Repair(s); return r }
	title, artist, album := fix(it.Title()), fix(it.Artist()), fix(it.Album())
	artists := []string{artist}
	if aa := fix(it.Tag("ALBUMARTIST")); aa != "" && text.Normalize(aa) != text.Normalize(artist) {
		artists = append(artists, aa)
	}
	for _, a := range artists {
		q := url.Values{"artist_name": {a}, "track_name": {title}, "duration": {strconv.Itoa(dur)}}
		if album != "" {
			q.Set("album_name", album)
		}
		var rec record
		err := f.http.JSON(ctx, "lrclib", BaseURL+"/get?"+q.Encode(), &rec)
		if err == nil {
			return &rec, nil
		}
		if !httpx.IsRejected(err) {
			return nil, err
		}
		slog.Debug("lyrics get rejected", "track", label(it), "err", err)
	}

	q := url.Values{"track_name": {title}, "artist_name": {artist}}
	var recs []record
	if err := f.http.JSON(ctx, "lrclib", BaseURL+"/search?"+q.Encode(), &recs); err != nil {
		if httpx.IsRejected(err) {
			return nil, nil
		}
		return nil, err
	}
	var best *record
	for i := range recs {
		r := &recs[i]
		if math.Abs(r.Duration-it.Length.Seconds()) > float64(f.cfg.Tolerance) ||
			text.Similarity(r.Track, title) < f.cfg.Similarity ||
			text.Similarity(r.Artist, artist) < f.cfg.Similarity {
			continue
		}
		if best == nil || r.Synced != "" && best.Synced == "" {
			best = r
		}
	}
	return best, nil
}

func label(it *library.Item) string {
	return it.Artist() + " - " + it.Album() + " - " + it.Title()
}
