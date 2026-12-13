package scan

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"go.senan.xyz/taglib"

	"github.com/nizarcan/sleeve/internal/config"
	"github.com/nizarcan/sleeve/internal/library"
	"github.com/nizarcan/sleeve/internal/progress"
	"github.com/nizarcan/sleeve/internal/worker"
)

type Options struct {
	Full       bool // re-read unchanged files
	ForcePrune bool // ignore prune_max_ratio
}

type Result struct {
	Files, New, Updated, Unchanged, Removed, Errors int
}

func (r Result) String() string {
	return fmt.Sprintf("files=%d new=%d updated=%d unchanged=%d removed=%d errors=%d",
		r.Files, r.New, r.Updated, r.Unchanged, r.Removed, r.Errors)
}

type found struct {
	rel   string
	mtime int64
	size  int64
}

func Run(ctx context.Context, cfg *config.Config, db *library.DB, opt Options) (Result, error) {
	var res Result
	root := cfg.Directory
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		return res, fmt.Errorf("library directory %s is unavailable", root)
	}

	byPath, err := db.ScanIndex()
	if err != nil {
		return res, err
	}

	files, err := walk(ctx, root, cfg.Scan)
	if err != nil {
		return res, err
	}
	res.Files = len(files)

	var todo []found
	seen := make(map[string]bool, len(files))
	for _, f := range files {
		seen[f.rel] = true
		if old, ok := byPath[f.rel]; ok && !opt.Full && old.Mtime == f.mtime && old.Size == f.size {
			res.Unchanged++
			continue
		}
		todo = append(todo, f)
	}

	var gone []string
	for p := range byPath {
		if !seen[p] {
			gone = append(gone, p)
		}
	}
	sort.Strings(gone)
	if len(gone) > 0 {
		ratio := float64(len(gone)) / float64(len(byPath))
		switch {
		case len(files) == 0:
			return res, fmt.Errorf("no audio files under %s; refusing to drop %d items", root, len(gone))
		case !opt.ForcePrune && len(byPath) >= 20 && ratio > cfg.Scan.PruneMaxRatio:
			return res, fmt.Errorf("%d of %d items vanished (> %.0f%%); refusing to prune, rerun with --force-prune",
				len(gone), len(byPath), cfg.Scan.PruneMaxRatio*100)
		}
	}

	if len(todo) == 0 && len(gone) == 0 {
		return res, nil
	}

	results := worker.Map(ctx, cfg.Workers, todo, func(f found) *library.Item {
		return read(root, f)
	})

	tx, err := db.Begin()
	if err != nil {
		return res, err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	pending := 0
	commit := func() error {
		if err := tx.Commit(); err != nil {
			return err
		}
		tx, err = db.Begin()
		pending = 0
		return err
	}
	prog := progress.Start("scan", len(todo), nil)
	defer prog.Stop()
	newDirs := map[string]int{}
	for it := range results {
		prog.Add()
		if it.Error != "" {
			res.Errors++
			slog.Warn("unreadable", "path", it.Path, "err", it.Error)
		}
		if _, ok := byPath[it.Path]; !ok {
			res.New++
			newDirs[path.Dir(it.Path)]++
		} else {
			res.Updated++
			slog.Debug("updated", "path", it.Path)
		}
		if err := tx.Upsert(it); err != nil {
			return res, err
		}
		if pending++; pending >= 200 {
			if err := commit(); err != nil {
				return res, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		// Keep what was read; skip pruning on a partial walk.
		_ = tx.Commit()
		tx = nil
		return res, err
	}
	for _, p := range gone {
		slog.Info("removed", "path", p)
		if err := tx.Delete(p); err != nil {
			return res, err
		}
		res.Removed++
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	tx = nil

	for _, d := range slices.Sorted(maps.Keys(newDirs)) {
		slog.Info("added", "dir", d, "tracks", newDirs[d])
	}
	return res, nil
}

func walk(ctx context.Context, root string, sc config.Scan) ([]found, error) {
	exts := sc.AudioExtSet()
	var out []found
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			slog.Warn("walk", "path", p, "err", err)
			if d != nil && d.IsDir() && p != root {
				return fs.SkipDir
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if p == root {
			return nil
		}
		if sc.Ignored(d.Name()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() || !exts[strings.ToLower(filepath.Ext(p))] {
			return nil
		}
		info, err := os.Stat(p) // follows symlinks
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		out = append(out, found{rel: filepath.ToSlash(rel), mtime: info.ModTime().UnixNano(), size: info.Size()})
		return nil
	})
	return out, err
}

func read(root string, f found) *library.Item {
	it := &library.Item{Path: f.rel, Mtime: f.mtime, Size: f.size, ScannedAt: time.Now().Unix(), Tags: map[string][]string{}}
	abs := filepath.Join(root, filepath.FromSlash(f.rel))
	tags, err := taglib.ReadTags(abs)
	if err == nil {
		var props taglib.Properties
		props, err = taglib.ReadProperties(abs)
		it.Tags = tags
		it.Format = props.Format
		it.Codec = props.InnerCodec
		it.Length = props.Length
		it.Bitrate = int(props.BitRate)
		it.SampleRate = int(props.SampleRate)
		it.BitDepth = int(props.BitDepth)
		it.Channels = int(props.Channels)
		it.Images = len(props.Images)
	}
	if err != nil {
		if errors.Is(err, taglib.ErrInvalidFile) {
			err = errors.New("not a readable audio file")
		}
		it.Error = err.Error()
	}
	return it
}
