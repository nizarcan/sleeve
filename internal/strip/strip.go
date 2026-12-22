// Package strip implements the manual strip-embedded command. For each album
// it extracts an embedded cover to a sidecar when one is missing, compacts the
// audio files' metadata to remove embedded artwork and padding, and optionally
// compacts padding-only files with --compact-padding. It is never wired into
// watch, run, scan, or art.
package strip

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"

	"go.senan.xyz/taglib"

	"github.com/nizarcan/sleeve/internal/art"
	"github.com/nizarcan/sleeve/internal/config"
	"github.com/nizarcan/sleeve/internal/fsutil"
	"github.com/nizarcan/sleeve/internal/library"
	"github.com/nizarcan/sleeve/internal/progress"
	"github.com/nizarcan/sleeve/internal/worker"
)

type Options struct {
	DryRun         bool
	CompactPadding bool
}

type Result struct {
	Albums          int
	ExistingSidecar int
	Extracted       int
	Tracks          int
	Compacted       int
	Images          int
	ImageBytes      int64
	Reclaimed       int64
	Skipped         int
	Errors          int
}

func (r Result) String() string {
	return fmt.Sprintf("albums=%d existing_sidecar=%d extracted=%d tracks=%d compacted=%d images=%d image_bytes=%d reclaimed_bytes=%d skipped=%d errors=%d",
		r.Albums, r.ExistingSidecar, r.Extracted, r.Tracks, r.Compacted, r.Images, r.ImageBytes, r.Reclaimed, r.Skipped, r.Errors)
}

type Runner struct {
	cfg        *config.Config
	db         *library.DB
	hasSidecar func(string) bool
	Logger     *slog.Logger
}

// New creates a Runner. hasSidecar should use the art fetcher's sidecar rules
// (for example art.Fetcher.HasSidecar).
func New(cfg *config.Config, db *library.DB, hasSidecar func(string) bool) *Runner {
	return &Runner{cfg: cfg, db: db, hasSidecar: hasSidecar}
}

func (r *Runner) log() *slog.Logger {
	if r.Logger != nil {
		return r.Logger
	}
	return slog.Default()
}

func (r *Runner) sidecar(dir string) bool {
	return r.hasSidecar != nil && r.hasSidecar(dir)
}

func (r *Runner) Run(ctx context.Context, albums []*library.Album, opt Options) Result {
	var (
		mu  sync.Mutex
		res Result
	)
	var w *library.Writer
	if !opt.DryRun && r.db != nil {
		w = r.db.Writer()
	}
	prog := progress.StartWith("strip-embedded", len(albums), func() string {
		mu.Lock()
		defer mu.Unlock()
		return res.String()
	}, progress.Options{Logger: r.log()})
	defer prog.Stop()

	worker.ForEach(ctx, r.cfg.Workers, albums, func(al *library.Album) {
		ar := r.album(ctx, w, al, opt)
		mu.Lock()
		res.Albums += ar.albums
		res.ExistingSidecar += ar.existingSidecar
		res.Extracted += ar.extracted
		res.Tracks += ar.tracks
		res.Compacted += ar.compacted
		res.Images += ar.images
		res.ImageBytes += ar.imageBytes
		res.Reclaimed += ar.reclaimed
		res.Skipped += ar.skipped
		res.Errors += ar.errors
		mu.Unlock()
		prog.Add()
	})
	if w != nil {
		if err := w.Flush(); err != nil {
			r.log().Error("strip-embedded index", "err", err)
			mu.Lock()
			res.Errors++
			mu.Unlock()
		}
	}
	return res
}

type albumResult struct {
	albums          int
	existingSidecar int
	extracted       int
	tracks          int
	compacted       int
	images          int
	imageBytes      int64
	reclaimed       int64
	skipped         int
	errors          int
}

type trackState struct {
	item   *library.Item
	path   string
	format string
}

func (r *Runner) album(ctx context.Context, w *library.Writer, al *library.Album, opt Options) albumResult {
	res := albumResult{albums: 1}
	log := r.log()
	label := albumLabel(al)
	dir := filepath.Join(r.cfg.Directory, filepath.FromSlash(al.Dir))
	if ctx.Err() != nil {
		res.skipped++
		return res
	}

	// Confirm the real embedded-image state from disk; the index can be stale.
	var imageTracks, noImageTracks []trackState
	for _, it := range al.Items {
		if ctx.Err() != nil {
			res.skipped++
			return res
		}
		p := filepath.Join(r.cfg.Directory, filepath.FromSlash(it.Path))
		props, err := taglib.ReadProperties(p)
		if err != nil {
			log.Warn("strip-embedded read", "album", label, "path", it.Path, "err", err)
			res.errors++
			continue
		}
		info, err := trackArtStats(p, props)
		if err != nil {
			log.Warn("strip-embedded read", "album", label, "path", it.Path, "err", err)
			res.errors++
			continue
		}
		ts := trackState{item: it, path: p, format: props.Format}
		if info.count > 0 {
			imageTracks = append(imageTracks, ts)
		} else {
			noImageTracks = append(noImageTracks, ts)
		}
	}

	if len(imageTracks) == 0 {
		if !opt.CompactPadding {
			if res.errors == 0 {
				log.Debug("strip-embedded skip", "album", label, "reason", "no embedded art")
			}
			res.skipped++
			return res
		}
		if len(noImageTracks) == 0 {
			res.skipped++
			return res
		}
		if !r.sidecar(dir) {
			log.Debug("strip-embedded skip", "album", label, "reason", "no sidecar for padding compaction")
			res.skipped++
			return res
		}
		res.existingSidecar++
		log.Debug("strip-embedded sidecar", "album", label, "state", "existing")
	} else if r.sidecar(dir) {
		res.existingSidecar++
		log.Debug("strip-embedded sidecar", "album", label, "state", "existing")
	} else {
		src := imageTracks[0]
		data, err := firstEmbeddedImage(src.path, src.format)
		if err != nil {
			log.Warn("strip-embedded extract", "album", label, "track", src.item.Path, "err", err)
			res.errors++
			return res
		}
		if len(data) == 0 {
			log.Warn("strip-embedded extract", "album", label, "track", src.item.Path, "err", errors.New("no embedded image data"))
			res.errors++
			return res
		}
		out, width, err := art.Prepare(data, r.cfg.Art.MaxWidth, r.cfg.Art.MinWidth, r.cfg.Art.Quality)
		data = nil
		if err != nil {
			log.Warn("strip-embedded extract", "album", label, "track", src.item.Path, "err", err)
			res.errors++
			return res
		}
		filename := r.cfg.Art.Filename
		cover := filepath.Join(dir, filename)
		coverRel := path.Join(al.Dir, filename)
		if opt.DryRun {
			res.extracted++
			log.Info("strip-embedded would extract", "album", label, "track", src.item.Path, "cover", coverRel, "width", width, "cover_bytes", len(out))
		} else if err := fsutil.WriteNew(cover, out, 0o644); err == nil {
			res.extracted++
			log.Info("strip-embedded extracted", "album", label, "track", src.item.Path, "cover", coverRel, "width", width, "cover_bytes", len(out))
		} else if errors.Is(err, fsutil.ErrExists) && r.sidecar(dir) {
			// A sidecar appeared between the check and the write; keep it and strip.
			res.existingSidecar++
			log.Info("strip-embedded sidecar appeared; kept existing", "album", label, "cover", coverRel)
		} else {
			log.Warn("strip-embedded extract", "album", label, "cover", coverRel, "err", err)
			res.errors++
			return res
		}
		out = nil
	}

	// Only compact after a valid sidecar exists (or was already present), so an
	// album never loses its artwork.
	var strippedTracks, compactedTracks, removedImages int
	var removedImageBytes, reclaimed int64
	for _, tr := range imageTracks {
		if ctx.Err() != nil {
			break
		}
		out, err := rewriteTrack(tr.path, opt.DryRun, true)
		if err != nil {
			log.Warn("strip-embedded strip", "album", label, "path", tr.item.Path, "err", err)
			res.errors++
			continue
		}
		if !out.changed {
			continue
		}
		strippedTracks++
		removedImages += out.images
		removedImageBytes += out.imageBytes
		reclaimed += out.reclaimed
		if err := r.updateIndex(w, tr, opt.DryRun); err != nil {
			log.Warn("strip-embedded index", "album", label, "path", tr.item.Path, "err", err)
			res.errors++
		}
	}
	if opt.CompactPadding {
		for _, tr := range noImageTracks {
			if ctx.Err() != nil {
				break
			}
			out, err := rewriteTrack(tr.path, opt.DryRun, false)
			if err != nil {
				log.Warn("strip-embedded compact", "album", label, "path", tr.item.Path, "err", err)
				res.errors++
				continue
			}
			if !out.changed {
				continue
			}
			compactedTracks++
			reclaimed += out.reclaimed
			if err := r.updateIndex(w, tr, opt.DryRun); err != nil {
				log.Warn("strip-embedded index", "album", label, "path", tr.item.Path, "err", err)
				res.errors++
			}
		}
	}
	res.tracks += strippedTracks
	res.compacted += compactedTracks
	res.images += removedImages
	res.imageBytes += removedImageBytes
	res.reclaimed += reclaimed
	if strippedTracks > 0 || compactedTracks > 0 {
		attrs := []any{
			"album", label,
			"tracks", strippedTracks,
			"compacted", compactedTracks,
			"images", removedImages,
			"image_bytes", removedImageBytes,
			"reclaimed_bytes", reclaimed,
		}
		switch {
		case strippedTracks > 0 && opt.DryRun:
			log.Info("strip-embedded would strip", attrs...)
		case strippedTracks > 0:
			log.Info("strip-embedded stripped", attrs...)
		case opt.DryRun:
			log.Info("strip-embedded would compact", attrs...)
		default:
			log.Info("strip-embedded compacted", attrs...)
		}
	}
	return res
}

func (r *Runner) updateIndex(w *library.Writer, tr trackState, dryRun bool) error {
	if dryRun || w == nil {
		return nil
	}
	info, err := os.Stat(tr.path)
	if err != nil {
		return err
	}
	return w.SetItemFileState(tr.item.Path, info.ModTime().UnixNano(), info.Size(), 0)
}

func sameTags(a, b map[string][]string) bool {
	return maps.EqualFunc(a, b, func(x, y []string) bool { return slices.Equal(x, y) })
}

func albumLabel(a *library.Album) string {
	if a.Name == "" {
		return a.Dir
	}
	if a.AlbumArtist == "" {
		return a.Name
	}
	return a.AlbumArtist + " - " + a.Name
}
