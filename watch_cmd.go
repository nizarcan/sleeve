package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/nizarcan/sleeve/internal/art"
	"github.com/nizarcan/sleeve/internal/library"
	"github.com/nizarcan/sleeve/internal/lyrics"
	"github.com/nizarcan/sleeve/internal/scan"
)

type watcher struct {
	a           *app
	tidy        bool
	interval    time.Duration
	pending     bool // releases were held back last pass
	maintained  time.Time
	lastPass    atomic.Int64
	passStarted atomic.Int64 // UnixNano while a pass is running, 0 when idle
}

// cmdWatch keeps the library up to date: each pass indexes changes, tidies
// settled releases (with watch.tidy), fetches art and lyrics for anything
// new, and asks Navidrome to scan. Passes run on an interval or on POST
// /trigger.
func cmdWatch(ctx context.Context, a *app, args []string) error {
	fs := flags("watch")
	interval := fs.Duration("interval", a.cfg.Watch.Interval, "time between passes")
	listen := fs.String("listen", a.cfg.Watch.Listen, "address for /healthz and POST /trigger (empty: off)")
	doTidy := fs.Bool("tidy", a.cfg.Watch.Tidy, "tidy settled new releases (moves files)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	w := &watcher{a: a, tidy: *doTidy, interval: max(*interval, time.Second)}
	trigger := make(chan struct{}, 1)

	if *listen != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("/healthz", w.handleHealthz)
		mux.HandleFunc("/trigger", func(rw http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.Error(rw, "POST only", http.StatusMethodNotAllowed)
				return
			}
			select {
			case trigger <- struct{}{}:
			default:
			}
			rw.WriteHeader(http.StatusAccepted)
		})
		srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("watch: http", "err", err)
			}
		}()
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
		}()
	}

	slog.Info("watch: started", "directory", a.cfg.Directory, "interval", w.interval, "tidy", w.tidy,
		"navidrome", a.cfg.Navidrome.URL != "", "listen", *listen)
	timer := time.NewTimer(w.interval)
	defer timer.Stop()
	for {
		w.pass(ctx)
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(w.interval)
		select {
		case <-ctx.Done():
			slog.Info("watch: stopped")
			return nil
		case <-timer.C:
		case <-trigger:
			slog.Info("watch: triggered")
		}
	}
}

func (w *watcher) handleHealthz(rw http.ResponseWriter, _ *http.Request) {
	maxStale := 3*w.interval + time.Minute
	maxRun := max(maxStale, 30*time.Minute)
	if started := w.passStarted.Load(); started > 0 {
		if el := time.Since(time.Unix(0, started)); el < maxRun {
			_, _ = rw.Write([]byte("ok\n"))
			return
		} else {
			http.Error(rw, fmt.Sprintf("pass stuck for %s", el.Round(time.Second)), http.StatusServiceUnavailable)
			return
		}
	}
	last := w.lastPass.Load()
	if last == 0 || time.Since(time.Unix(0, last)) < maxStale {
		_, _ = rw.Write([]byte("ok\n"))
		return
	}
	http.Error(rw, "last pass "+time.Unix(0, last).Format(time.RFC3339), http.StatusServiceUnavailable)
}

func (w *watcher) pass(ctx context.Context) {
	w.passStarted.Store(time.Now().UnixNano())
	defer func() {
		w.passStarted.Store(0)
		w.lastPass.Store(time.Now().UnixNano())
	}()
	a := w.a

	res, err := scan.Run(ctx, a.cfg, a.db, scan.Options{})
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("watch: scan", "err", err)
		}
		return
	}
	changed := res.New+res.Updated+res.Removed > 0
	var items []*library.Item
	var albums []*library.Album
	if changed {
		slog.Info("watch: scan", "result", res.String())
		if res.Removed > 0 || res.Updated > 0 {
			items, albums, err = a.load()
			if err != nil {
				slog.Error("watch: load", "err", err)
				return
			}
			if _, err := a.db.PruneAlbumStates(albums); err != nil {
				slog.Warn("watch: prune album states", "err", err)
			}
		}
	}

	moved := 0
	if w.tidy && (changed || w.pending) {
		moved = w.tidyPass(ctx, items)
		if moved > 0 {
			// Paths changed on disk and in DB; invalidate cached snapshot.
			items, albums = nil, nil
		}
	}
	if ctx.Err() != nil {
		return
	}

	if changed || moved > 0 || time.Since(w.maintained) >= a.cfg.Watch.Maintenance {
		if items == nil {
			items, albums, err = a.load()
			if err != nil {
				slog.Error("watch: load", "err", err)
				return
			}
		}
		if _, err := doArt(ctx, a, albums, art.Options{}); err != nil && ctx.Err() == nil {
			slog.Error("watch: art", "err", err)
		}
		if ctx.Err() != nil {
			return
		}
		doLyrics(ctx, a, items, lyrics.Options{})
		if ctx.Err() == nil {
			w.maintained = time.Now()
		}
	}
	// Moves already ran between two Navidrome scans; new files need one.
	if changed && moved == 0 {
		if nd := a.navidrome(); nd != nil {
			if _, err := nd.Scan(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("watch: navidrome scan", "err", err)
			}
		}
	}
}

// tidyPass moves at most tidy.max_releases settled releases per pass and
// remembers whether more are waiting.
func (w *watcher) tidyPass(ctx context.Context, items []*library.Item) int {
	a := w.a
	run, err := planTidy(a, items, a.cfg.Tidy.Settle, true)
	if err != nil {
		slog.Error("watch: tidy plan", "err", err)
		return 0
	}
	if limit := a.cfg.Tidy.MaxReleases; limit > 0 && len(run.plan.Releases) > limit {
		run.waiting += len(run.plan.Releases) - limit
		run.plan.Releases = run.plan.Releases[:limit]
	}
	w.pending = run.waiting > 0 || (run.lean != nil && len(run.lean.Busy) > 0)
	if run.waiting > 0 {
		slog.Info("watch: tidy waiting", "releases", run.waiting)
	}
	moved, err := applyTidy(ctx, a, run)
	if err != nil {
		slog.Error("watch: tidy", "err", err)
	}
	return moved
}
