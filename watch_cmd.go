package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/nizarcan/sleeve/internal/art"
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
	passRunning atomic.Bool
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
	if err := fs.Parse(args); err != nil {
		return err
	}
	w := &watcher{a: a, tidy: *doTidy, interval: max(*interval, time.Second)}
	trigger := make(chan struct{}, 1)

	if *listen != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("/healthz", func(rw http.ResponseWriter, _ *http.Request) {
			last := time.Unix(0, w.lastPass.Load())
			if w.lastPass.Load() == 0 || w.passRunning.Load() || time.Since(last) < 3*w.interval+time.Minute {
				rw.Write([]byte("ok\n"))
				return
			}
			http.Error(rw, "last pass "+last.Format(time.RFC3339), http.StatusServiceUnavailable)
		})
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
		defer srv.Shutdown(context.Background())
	}

	slog.Info("watch: started", "directory", a.cfg.Directory, "interval", w.interval, "tidy", w.tidy,
		"navidrome", a.cfg.Navidrome.URL != "", "listen", *listen)
	tick := time.NewTicker(w.interval)
	defer tick.Stop()
	for {
		w.pass(ctx)
		select {
		case <-ctx.Done():
			slog.Info("watch: stopped")
			return nil
		case <-tick.C:
		case <-trigger:
			slog.Info("watch: triggered")
		}
	}
}

func (w *watcher) pass(ctx context.Context) {
	w.passRunning.Store(true)
	defer func() {
		w.passRunning.Store(false)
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
	if changed {
		slog.Info("watch: scan", "result", res.String())
		_, albums, err := a.load()
		if err == nil {
			a.db.PruneAlbumStates(albums)
		}
	}

	moved := 0
	if w.tidy && (changed || w.pending) {
		moved = w.tidyPass(ctx)
	}
	if ctx.Err() != nil {
		return
	}

	if changed || moved > 0 || time.Since(w.maintained) >= a.cfg.Watch.Maintenance {
		items, albums, err := a.load()
		if err != nil {
			slog.Error("watch: load", "err", err)
			return
		}
		doArt(ctx, a, albums, art.Options{})
		doLyrics(ctx, a, items, lyrics.Options{})
		w.maintained = time.Now()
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
func (w *watcher) tidyPass(ctx context.Context) int {
	a := w.a
	run, err := planTidy(a, a.cfg.Tidy.Settle, true)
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
