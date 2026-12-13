package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nizarcan/sleeve/internal/library"
	"github.com/nizarcan/sleeve/internal/navidrome"
	"github.com/nizarcan/sleeve/internal/scan"
	"github.com/nizarcan/sleeve/internal/split"
	"github.com/nizarcan/sleeve/internal/tidy"
)

func (a *app) navidrome() *navidrome.Client {
	if a.nd != nil {
		return a.nd
	}
	n := a.cfg.Navidrome
	if n.URL == "" {
		return nil
	}
	c := navidrome.New(n.URL, n.User, n.Password)
	if a.navidromePoll > 0 {
		c.Poll = a.navidromePoll
	}
	a.nd = c
	return c
}

// remember records the current modification time of folders we changed, so
// later settle checks do not mistake our own work for new activity.
func (a *app) remember(dirs []string) {
	if a.ours == nil {
		a.ours = map[string]time.Time{}
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for d, t := range a.ours {
		if t.Before(cutoff) {
			delete(a.ours, d)
		}
	}
	for _, d := range dirs {
		if info, err := os.Stat(filepath.Join(a.cfg.Directory, filepath.FromSlash(d))); err == nil {
			a.ours[d] = info.ModTime()
		}
	}
}

type tidyRun struct {
	plan    *tidy.Plan
	lean    *tidy.LeanPlan // nil when lean is off
	waiting int            // releases held back: still changing, or over the batch size
}

// planTidy plans renames and lean for folders that have settled. The index
// must be current. If items is non-nil it is reused instead of querying SQLite.
func planTidy(a *app, items []*library.Item, settle time.Duration, lean bool) (*tidyRun, error) {
	if items == nil {
		var err error
		items, err = a.db.Items()
		if err != nil {
			return nil, err
		}
	}
	snap, err := tidy.Take(a.cfg.Directory, a.cfg.Scan.Ignore, settle, a.ours)
	if err != nil {
		return nil, err
	}
	audioExts := a.cfg.Scan.AudioExtSet()
	rips := tidy.UnsplitRips(a.cfg.Directory, snap, audioExts)
	run := &tidyRun{}
	run.plan, run.waiting = tidy.BuildWith(items, snap.Paths(), tidy.BuildOptions{
		Disc:      a.disc,
		AudioExts: audioExts,
		Rips:      rips,
	}).Settled(snap)
	if lean {
		run.lean = tidy.PlanLeanWith(a.cfg.Directory, snap, tidy.LeanOptions{
			Keep:          a.cfg.Tidy.Keep,
			AudioExts:     audioExts,
			CoverFilename: a.cfg.Art.Filename,
		})
	}
	return run, nil
}

// applyTidy moves the planned releases between two Navidrome scans (when
// configured), leans, keeps the index in step, and runs the hook. It returns
// the number of files moved.
func applyTidy(ctx context.Context, a *app, run *tidyRun) (int, error) {
	root := a.cfg.Directory
	if len(run.plan.Releases) == 0 {
		if run.lean != nil && (len(run.lean.Delete) > 0 || len(run.lean.Renames) > 0) {
			if err := tidy.ApplyLean(root, run.lean, nil); err != nil {
				return 0, err
			}
			a.remember(run.lean.Touched())
			slog.Info("lean", "result", run.lean.Summary())
		}
		return 0, nil
	}
	if err := tidy.Check(root, run.plan); err != nil {
		return 0, fmt.Errorf("pre-flight:\n%w", err)
	}
	undoDir := filepath.Join(filepath.Dir(a.cfg.Library), "tidy")
	if err := os.MkdirAll(undoDir, 0o755); err != nil {
		return 0, err
	}
	uf, err := os.CreateTemp(undoDir, "undo-"+time.Now().UTC().Format("20060102T150405Z")+"-*.jsonl")
	if err != nil {
		return 0, err
	}
	defer uf.Close()
	undoPath := uf.Name()

	audioExts := a.cfg.Scan.AudioExtSet()
	movedAudio := map[string]bool{}
	onMove := func(w *library.Writer) func(tidy.Move) error {
		return func(m tidy.Move) error {
			e := strings.ToLower(path.Ext(m.Src))
			if audioExts[e] || movedAudio[m.Src] {
				delete(movedAudio, m.Src)
				movedAudio[m.Dst] = true
				return w.RenameItem(m.Src, m.Dst)
			}
			return nil
		}
	}

	w := a.db.Writer()
	moved := 0
	err = aligned(ctx, a.navidrome(), func() error {
		n, err := tidy.Apply(root, run.plan, uf, onMove(w))
		moved = n
		slog.Info("tidy", "moved", n, "releases", len(run.plan.Releases), "undo", undoPath)
		if err != nil {
			_ = w.Flush()
			return err
		}
		a.remember(run.plan.Touched())
		var touched []string
		for _, r := range run.plan.Releases {
			if err := w.RenameAlbumDir(r.Source, r.Dest); err != nil {
				_ = w.Flush()
				return err
			}
			touched = append(touched, r.Source, r.Dest)
		}
		// Flush SQLite immediately after moves complete, before the second
		// Navidrome scan, so disk and DB stay in sync even if interrupted.
		if err := w.Flush(); err != nil {
			return err
		}
		if run.lean == nil {
			return nil
		}
		// Re-plan lean on the new layout; our own moves do not count as activity.
		snap, err := tidy.Take(root, a.cfg.Scan.Ignore, a.cfg.Tidy.Settle, a.ours)
		if err != nil {
			return err
		}
		snap.Allow(touched)
		lp := tidy.PlanLeanWith(root, snap, tidy.LeanOptions{
			Keep:          a.cfg.Tidy.Keep,
			AudioExts:     audioExts,
			CoverFilename: a.cfg.Art.Filename,
		})
		if err := tidy.ApplyLean(root, lp, uf); err != nil {
			return err
		}
		a.remember(lp.Touched())
		slog.Info("lean", "result", lp.Summary())
		return nil
	})
	if err != nil {
		return moved, fmt.Errorf("%w (undo log: %s)", err, undoPath)
	}
	runHook(ctx, a, run.plan)
	return moved, nil
}

type hookRelease struct {
	Source string `json:"source"`
	Dest   string `json:"dest"`
	Files  int    `json:"files"`
}

// runHook runs tidy.hook with {"root": ..., "releases": [...]} on stdin.
// Failures are logged; the files have already moved.
func runHook(ctx context.Context, a *app, p *tidy.Plan) {
	if a.cfg.Tidy.Hook == "" || len(p.Releases) == 0 {
		return
	}
	ev := struct {
		Event    string        `json:"event"`
		Root     string        `json:"root"`
		Releases []hookRelease `json:"releases"`
	}{Event: "tidy", Root: a.cfg.Directory}
	for _, r := range p.Releases {
		ev.Releases = append(ev.Releases, hookRelease{r.Source, r.Dest, len(r.Moves)})
	}
	body, err := json.Marshal(ev)
	if err != nil {
		slog.Warn("hook marshal failed", "err", err)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", a.cfg.Tidy.Hook)
	cmd.Stdin = bytes.NewReader(body)
	cmd.Env = append(os.Environ(), "SLEEVE_EVENT=tidy", "SLEEVE_DIRECTORY="+a.cfg.Directory)
	out, err := cmd.CombinedOutput()
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			slog.Info("hook", "out", line)
		}
	}
	if err != nil {
		slog.Warn("hook failed", "err", err)
	}
}

func cmdTidy(ctx context.Context, a *app, args []string) error {
	fs := flags("tidy")
	apply := fs.Bool("apply", false, "move and delete (default: print the plan)")
	undo := fs.String("undo", "", "revert the moves in this undo log")
	noLean := fs.Bool("no-lean", false, "only rename; keep extra files")
	maxRel := fs.Int("max-releases", a.cfg.Tidy.MaxReleases, "refuse to apply larger plans")
	settle := fs.Duration("settle", a.cfg.Tidy.Settle, "skip folders changed more recently than this")
	list := fs.Bool("list", false, "print every move, deletion and note")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	if *undo != "" {
		f, err := os.Open(*undo)
		if err != nil {
			return err
		}
		defer f.Close()
		w := a.db.Writer()
		return aligned(ctx, a.navidrome(), func() error {
			n, err := tidy.Undo(a.cfg.Directory, f, func(m tidy.Move) error { return w.RenameItem(m.Src, m.Dst) })
			slog.Info("undo", "renamed", n)
			if ferr := w.Flush(); err == nil {
				err = ferr
			}
			return err
		})
	}

	items, _, err := doScanLoad(ctx, a, scan.Options{})
	if err != nil {
		return err
	}
	run, err := planTidy(a, items, *settle, !*noLean)
	if err != nil {
		return err
	}
	printPlan(run, *list)
	if !*apply {
		fmt.Println("\ndry run; rerun with --apply")
		return nil
	}
	if *maxRel > 0 && len(run.plan.Releases) > *maxRel {
		return fmt.Errorf("%d releases to move exceeds --max-releases %d; review the plan", len(run.plan.Releases), *maxRel)
	}
	_, err = applyTidy(ctx, a, run)
	return err
}

// aligned runs fn between two Navidrome scans, so each moved file's old and
// new path are seen by the same scan and Navidrome re-links it.
func aligned(ctx context.Context, nd *navidrome.Client, fn func() error) error {
	if nd == nil {
		slog.Warn("navidrome is not configured; moves are not aligned to its scans")
		return fn()
	}
	slog.Info("navidrome: scanning before the move")
	before, err := nd.Scan(ctx)
	if err != nil {
		return fmt.Errorf("navidrome: %w; nothing moved", err)
	}
	if err := fn(); err != nil {
		return err
	}
	if st, err := nd.Status(ctx); err == nil && (st.Scanning || st.LastScan != before.LastScan) {
		slog.Warn("navidrome: another scan ran during the move; check Settings > Missing Files")
	}
	slog.Info("navidrome: scanning to re-link moved files")
	after, err := nd.Scan(ctx)
	if err != nil {
		return fmt.Errorf("navidrome: %w; files are moved, run a scan from the admin UI", err)
	}
	slog.Info("navidrome: done", "tracks", after.Count)
	return nil
}

func printPlan(run *tidyRun, list bool) {
	p := run.plan
	fmt.Printf("move: %d releases, %d files\n", len(p.Releases), p.Files())
	for _, r := range p.Releases {
		fmt.Printf("  %s\n    -> %s (%d files)\n", r.Source, r.Dest, len(r.Moves))
		if list {
			for _, m := range r.Moves {
				fmt.Printf("       %s -> %s\n", m.Src, m.Dst)
			}
		}
	}
	if run.waiting > 0 {
		fmt.Printf("still changing, skipped until settled: %d releases\n", run.waiting)
	}
	if len(p.Notes) > 0 {
		kinds := map[string][]string{}
		for _, n := range p.Notes {
			kinds[n.Kind] = append(kinds[n.Kind], n.Path)
		}
		fmt.Println("left in place:")
		for _, k := range slices.Sorted(maps.Keys(kinds)) {
			fmt.Printf("  %s: %d\n", k, len(kinds[k]))
			if list {
				for _, p := range kinds[k] {
					fmt.Printf("    %s\n", p)
				}
			}
		}
	}
	lean := run.lean
	if lean == nil {
		return
	}
	fmt.Println("lean (current layout):", lean.Summary())
	for _, r := range lean.Rips {
		fmt.Printf("  unsplit rip (sleeve split): %s\n", r)
	}
	if list {
		for _, r := range lean.Renames {
			fmt.Printf("  cover %s -> %s\n", r.From, r.To)
		}
		for _, f := range lean.Delete {
			fmt.Printf("  delete %s\n", f)
		}
	}
}

func cmdSplit(ctx context.Context, a *app, args []string) error {
	fs := flags("split")
	cue := fs.String("cue", "", "cue sheet in DIR (default: the only one)")
	enc := fs.String("encoding", "", "cue sheet encoding, e.g. windows-1251 (default UTF-8)")
	artist := fs.String("artist", "", "album artist (default: cue PERFORMER)")
	album := fs.String("album", "", "album (default: cue TITLE)")
	year := fs.Int("year", 0, "year (default: cue REM DATE)")
	strip := fs.String("strip", "", "regex removed from track titles, e.g. '^[A-D]\\d+\\.\\s*'")
	cover := fs.String("cover", "", "image in DIR to use as cover")
	originals := fs.String("originals", a.cfg.Split.Originals, "move the source rip here (outside the library)")
	dry := fs.Bool("dry-run", false, "show the result without writing")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		snap, err := tidy.Take(a.cfg.Directory, a.cfg.Scan.Ignore, 0, nil)
		if err != nil {
			return err
		}
		lp := tidy.PlanLeanWith(a.cfg.Directory, snap, tidy.LeanOptions{
			AudioExts:     a.cfg.Scan.AudioExtSet(),
			CoverFilename: a.cfg.Art.Filename,
		})
		if len(lp.Rips) == 0 {
			fmt.Println("no unsplit single-file rips")
		}
		for _, r := range lp.Rips {
			fmt.Println(r)
		}
		return nil
	}
	if fs.NArg() > 1 {
		return errors.New("split takes one folder")
	}
	opt := split.Options{
		Root:        a.cfg.Directory,
		Dir:         fs.Arg(0),
		Cue:         *cue,
		Encoding:    *enc,
		Artist:      *artist,
		Album:       *album,
		Year:        *year,
		Cover:       *cover,
		Originals:   *originals,
		DryRun:      *dry,
		ArtMaxWidth: a.cfg.Art.MaxWidth,
		ArtMinWidth: a.cfg.Art.MinWidth,
		ArtQuality:  a.cfg.Art.Quality,
		ArtFilename: a.cfg.Art.Filename,
	}
	if *strip != "" {
		re, err := regexp.Compile(*strip)
		if err != nil {
			return fmt.Errorf("--strip: %w", err)
		}
		opt.Strip = re
	}
	res, err := split.Run(ctx, opt)
	if res != nil {
		fmt.Printf("%s\n  %s\n", res.Dest, strings.Join(res.Tracks, "\n  "))
	}
	if err != nil || *dry {
		return err
	}
	origDir := fs.Arg(0)
	if filepath.IsAbs(origDir) {
		if r, rerr := filepath.Rel(a.cfg.Directory, origDir); rerr == nil {
			origDir = r
		}
	}
	slog.Info("split verified", "pcm_md5", res.PCMMD5, "originals", filepath.Join(*originals, origDir))
	slog.Info("the old single-file entry shows under Navidrome's Missing Files; lyrics and art arrive with the next run")
	return doScan(ctx, a, scan.Options{})
}
