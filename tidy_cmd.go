package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/nizarcan/sleeve/internal/navidrome"
	"github.com/nizarcan/sleeve/internal/scan"
	"github.com/nizarcan/sleeve/internal/split"
	"github.com/nizarcan/sleeve/internal/tidy"
)

func (a *app) navidrome() *navidrome.Client {
	n := a.cfg.Navidrome
	if n.URL == "" {
		return nil
	}
	c := navidrome.New(n.URL, n.User, n.Password)
	c.Poll = navidromePoll
	return c
}

var navidromePoll = 2 * time.Second

func cmdTidy(ctx context.Context, a *app, args []string) error {
	fs := flags("tidy")
	apply := fs.Bool("apply", false, "move and delete (default: print the plan)")
	undo := fs.String("undo", "", "revert the moves in this undo log")
	noLean := fs.Bool("no-lean", false, "only rename; keep extra files")
	maxRel := fs.Int("max-releases", a.cfg.Tidy.MaxReleases, "refuse to apply larger plans")
	list := fs.Bool("list", false, "print every move, deletion and note")
	if err := fs.Parse(args); err != nil {
		return err
	}
	root := a.cfg.Directory
	nd := a.navidrome()

	if *undo != "" {
		f, err := os.Open(*undo)
		if err != nil {
			return err
		}
		defer f.Close()
		w := a.db.Writer()
		err = aligned(ctx, nd, func() error {
			n, err := tidy.Undo(root, f, func(m tidy.Move) error { return w.RenameItem(m.Src, m.Dst) })
			slog.Info("undo", "renamed", n)
			return err
		})
		if ferr := w.Flush(); err == nil {
			err = ferr
		}
		return err
	}

	if err := doScan(ctx, a, scan.Options{}); err != nil {
		return err
	}
	items, _, err := a.load()
	if err != nil {
		return err
	}
	files, err := tidy.Walk(root, a.cfg.Scan.Ignore)
	if err != nil {
		return err
	}
	plan := tidy.Build(items, files, a.disc)
	var lean *tidy.LeanPlan
	if !*noLean {
		if lean, err = tidy.PlanLean(root, a.cfg.Scan.Ignore, a.cfg.Tidy.Keep); err != nil {
			return err
		}
	}
	printPlan(plan, lean, *list)

	if !*apply {
		fmt.Println("\ndry run; rerun with --apply")
		return nil
	}
	if len(plan.Releases) > *maxRel {
		return fmt.Errorf("%d releases to move exceeds --max-releases %d; review the plan", len(plan.Releases), *maxRel)
	}
	if err := tidy.Check(root, plan); err != nil {
		return fmt.Errorf("pre-flight:\n%w", err)
	}

	if len(plan.Releases) > 0 {
		undoPath := filepath.Join(filepath.Dir(a.cfg.Library), "tidy", "undo-"+time.Now().UTC().Format("20060102T150405Z")+".jsonl")
		if err := os.MkdirAll(filepath.Dir(undoPath), 0o755); err != nil {
			return err
		}
		uf, err := os.OpenFile(undoPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		defer uf.Close()
		w := a.db.Writer()
		err = aligned(ctx, nd, func() error {
			n, err := tidy.Apply(root, plan, uf, func(m tidy.Move) error { return w.RenameItem(m.Src, m.Dst) })
			slog.Info("tidy", "renamed", n, "releases", len(plan.Releases), "undo", undoPath)
			if err != nil {
				return err
			}
			for _, r := range plan.Releases {
				if err := w.RenameAlbumDir(r.Source, r.Dest); err != nil {
					return err
				}
			}
			return leanNow(a, root, *noLean, uf)
		})
		if ferr := w.Flush(); err == nil {
			err = ferr
		}
		if err != nil {
			return fmt.Errorf("%w (undo log: %s)", err, undoPath)
		}
		return nil
	}
	return leanNow(a, root, *noLean, nil)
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

func leanNow(a *app, root string, skip bool, undo io.Writer) error {
	if skip {
		return nil
	}
	lp, err := tidy.PlanLean(root, a.cfg.Scan.Ignore, a.cfg.Tidy.Keep)
	if err != nil {
		return err
	}
	if err := tidy.ApplyLean(root, lp, undo); err != nil {
		return err
	}
	slog.Info("lean", "result", lp.Summary())
	return nil
}

func printPlan(p *tidy.Plan, lean *tidy.LeanPlan, list bool) {
	fmt.Printf("move: %d releases, %d files\n", len(p.Releases), p.Files())
	for _, r := range p.Releases {
		fmt.Printf("  %s\n    -> %s (%d files)\n", r.Source, r.Dest, len(r.Moves))
		if list {
			for _, m := range r.Moves {
				fmt.Printf("       %s -> %s\n", m.Src, m.Dst)
			}
		}
	}
	if len(p.Notes) > 0 {
		kinds := map[string][]string{}
		for _, n := range p.Notes {
			kinds[n.Kind] = append(kinds[n.Kind], n.Path)
		}
		var ks []string
		for k := range kinds {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		fmt.Println("left in place:")
		for _, k := range ks {
			fmt.Printf("  %s: %d\n", k, len(kinds[k]))
			if list {
				for _, p := range kinds[k] {
					fmt.Printf("    %s\n", p)
				}
			}
		}
	}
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
	cover := fs.String("cover", "", "image in DIR to use as cover.jpg")
	originals := fs.String("originals", a.cfg.Split.Originals, "move the source rip here (outside the library)")
	dry := fs.Bool("dry-run", false, "show the result without writing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		lp, err := tidy.PlanLean(a.cfg.Directory, a.cfg.Scan.Ignore, nil)
		if err != nil {
			return err
		}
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
	opt := split.Options{Root: a.cfg.Directory, Dir: fs.Arg(0), Cue: *cue, Encoding: *enc, Artist: *artist,
		Album: *album, Year: *year, Cover: *cover, Originals: *originals, DryRun: *dry}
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
	slog.Info("split verified", "pcm_md5", res.PCMMD5, "originals", filepath.Join(*originals, fs.Arg(0)))
	slog.Info("the old single-file entry shows under Navidrome's Missing Files; lyrics and art arrive with the next run")
	return doScan(ctx, a, scan.Options{})
}
