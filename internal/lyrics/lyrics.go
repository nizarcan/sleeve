package lyrics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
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
	"github.com/nizarcan/sleeve/internal/worker"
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
	StatusCached       = "cached"

	DefaultBaseURL = "https://lrclib.net/api"
)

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
	cfg     config.Lyrics
	root    string
	http    *httpx.Client
	db      *library.DB
	BaseURL string
	Logger  *slog.Logger
}

func New(cfg *config.Config, h *httpx.Client, db *library.DB) *Fetcher {
	return &Fetcher{
		cfg:     cfg.Lyrics,
		root:    cfg.Directory,
		http:    h,
		db:      db,
		BaseURL: DefaultBaseURL,
		Logger:  slog.Default(),
	}
}

func (f *Fetcher) baseURL() string {
	if f.BaseURL != "" {
		return f.BaseURL
	}
	return DefaultBaseURL
}

func (f *Fetcher) log() *slog.Logger {
	if f.Logger != nil {
		return f.Logger
	}
	return slog.Default()
}

func (f *Fetcher) Run(ctx context.Context, items []*library.Item, opt Options, workers int) Result {
	var (
		mu  sync.Mutex
		res Result
	)
	w := f.db.Writer()
	readable := make([]*library.Item, 0, len(items))
	for _, it := range items {
		if it.Error == "" {
			readable = append(readable, it)
		}
	}
	prog := progress.StartWith("lyrics", len(readable), func() string {
		mu.Lock()
		defer mu.Unlock()
		return res.String()
	}, progress.Options{Logger: f.log()})
	defer prog.Stop()

	worker.ForEach(ctx, workers, readable, func(it *library.Item) {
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
		case StatusCached:
			res.Cached++
		case StatusUntagged:
			res.Untagged++
		default:
			res.Errors++
		}
		mu.Unlock()
		prog.Add()
	})
	if err := w.Flush(); err != nil {
		f.log().Error("lyrics state", "err", err)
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
	if status == StatusCached || opt.DryRun || unchanged(it.LyricsStatus, status) {
		return status
	}
	if err := w.SetLyrics(it.ID, status, time.Now()); err != nil {
		f.log().Error("lyrics state", "path", it.Path, "err", err)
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
	upgradePlain := false
	if _, err := os.Stat(lrc); err == nil {
		if opt.Recheck && it.LyricsStatus == StatusPlain {
			upgradePlain = true
		} else {
			return StatusPresent
		}
	}
	if emb := it.Tag("LYRICS"); emb != "" {
		if f.cfg.SkipEmbedded == "any" || f.cfg.SkipEmbedded == "synced" && library.IsSynced(emb) {
			return StatusEmbedded
		}
	}
	if !opt.Recheck {
		switch it.LyricsStatus {
		case StatusInstrumental:
			return StatusCached
		case StatusNotFound, StatusUntagged:
			if time.Since(time.Unix(it.LyricsChecked, 0)) < time.Duration(f.cfg.RecheckDays)*24*time.Hour {
				return StatusCached
			}
		}
	}
	if it.Title() == "" || it.Artist() == "" || it.Length <= 0 {
		if upgradePlain {
			return StatusPresent
		}
		return StatusUntagged
	}

	rec, err := f.lookup(ctx, it)
	if err != nil {
		f.log().Warn("lyrics", "track", label(it), "err", err)
		return StatusError
	}
	if upgradePlain {
		if rec == nil || strings.TrimSpace(rec.Synced) == "" {
			return StatusPresent
		}
		if opt.DryRun {
			f.log().Info("lyrics would upgrade", "track", label(it), "kind", StatusSynced)
			return StatusSynced
		}
		if err := fsutil.WriteReplace(lrc, []byte(rec.Synced), 0o644); err != nil {
			f.log().Warn("lyrics write", "path", lrc, "err", err)
			return StatusError
		}
		f.log().Info("lyrics upgraded", "track", label(it), "kind", StatusSynced)
		return StatusSynced
	}
	if rec == nil {
		f.log().Debug("lyrics not found", "track", label(it))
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
		f.log().Info("lyrics would write", "track", label(it), "kind", status)
		return status
	}
	if err := fsutil.WriteNew(lrc, []byte(body), 0o644); err != nil && !errors.Is(err, fsutil.ErrExists) {
		f.log().Warn("lyrics write", "path", lrc, "err", err)
		return StatusError
	}
	f.log().Info("lyrics", "track", label(it), "kind", status)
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

// isLookupMiss reports status codes that mean LRCLIB rejected or has no match
// for this specific query (404, or 400 e.g. out-of-range duration). Auth/WAF
// errors like 401/403 are NOT treated as misses.
func isLookupMiss(err error) bool {
	return httpx.IsStatus(err, http.StatusNotFound) || httpx.IsStatus(err, http.StatusBadRequest)
}

// lookup tries exact matches with track artist, primary artist, and album
// artist, then a search ranked by synced availability, album match, duration
// closeness, and title/artist similarity. nil means not found.
func (f *Fetcher) lookup(ctx context.Context, it *library.Item) (*record, error) {
	dur := int(math.Round(it.Length.Seconds()))
	fix := func(s string) string { r, _ := text.Repair(s); return r }
	title, artist, album := fix(it.Title()), fix(it.Artist()), fix(it.Album())
	base := f.baseURL()

	var artists []string
	addArtist := func(a string) {
		a = strings.TrimSpace(a)
		if a == "" {
			return
		}
		norm := text.Normalize(a)
		for _, prev := range artists {
			if text.Normalize(prev) == norm {
				return
			}
		}
		artists = append(artists, a)
	}
	addArtist(artist)
	addArtist(library.FirstArtist(artist))
	addArtist(fix(it.Tag("ALBUMARTIST")))

	for _, a := range artists {
		q := url.Values{"artist_name": {a}, "track_name": {title}, "duration": {strconv.Itoa(dur)}}
		if album != "" {
			q.Set("album_name", album)
		}
		var rec record
		err := f.http.JSON(ctx, "lrclib", base+"/get?"+q.Encode(), &rec)
		if err == nil {
			return &rec, nil
		}
		if !isLookupMiss(err) {
			return nil, err
		}
		f.log().Debug("lyrics get rejected", "track", label(it), "err", err)
	}

	q := url.Values{"track_name": {title}, "artist_name": {artists[0]}}
	var recs []record
	if err := f.http.JSON(ctx, "lrclib", base+"/search?"+q.Encode(), &recs); err != nil {
		if isLookupMiss(err) {
			return nil, nil
		}
		return nil, err
	}
	return bestMatch(recs, title, artists, album, it.Length.Seconds(), f.cfg.Tolerance, f.cfg.Similarity), nil
}

func bestMatch(recs []record, title string, artists []string, album string, trackDur float64, tol int, minSim float64) *record {
	var best *record
	bestScore := -1.0
	for i := range recs {
		r := &recs[i]
		diff := math.Abs(r.Duration - trackDur)
		if diff > float64(tol) {
			continue
		}
		titleSim := text.Similarity(r.Track, title)
		if titleSim < minSim {
			continue
		}
		artistSim := 0.0
		for _, a := range artists {
			artistSim = max(artistSim, text.Similarity(r.Artist, a))
		}
		if artistSim < minSim {
			continue
		}
		score := titleSim + artistSim
		if strings.TrimSpace(r.Synced) != "" {
			score += 10
		} else if !r.Instrumental && strings.TrimSpace(r.Plain) != "" {
			score += 1
		}
		if album != "" && r.Album != "" {
			score += text.Similarity(r.Album, album) * 0.5
		}
		if tol > 0 {
			score += (1 - diff/float64(tol)) * 0.25
		}
		if best == nil || score > bestScore {
			best = r
			bestScore = score
		}
	}
	return best
}

func label(it *library.Item) string {
	return it.Artist() + " - " + it.Album() + " - " + it.Title()
}
