package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/nizarcan/sleeve/internal/art"
	"github.com/nizarcan/sleeve/internal/query"
	"github.com/nizarcan/sleeve/internal/strip"
)

func cmdStripEmbedded(ctx context.Context, a *app, args []string) error {
	fs := flags("strip-embedded")
	apply := fs.Bool("apply", false, "extract missing sidecars and strip embedded images (default: dry run)")
	dryRun := fs.Bool("dry-run", false, "report the plan without writing (default)")
	compactPadding := fs.Bool("compact-padding", false, "also compact metadata padding/free on tracks without embedded images")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *apply && *dryRun {
		return errors.New("--apply and --dry-run cannot be used together")
	}
	q, err := query.Parse(fs.Args(), albumDefaults...)
	if err != nil {
		return err
	}
	_, albums, err := a.load()
	if err != nil {
		return err
	}
	albums = query.Filter(q, albums)
	f, err := art.New(a.cfg, a.http, a.db)
	if err != nil {
		return err
	}
	opt := strip.Options{DryRun: !*apply, CompactPadding: *compactPadding}
	start := time.Now()
	res := strip.New(a.cfg, a.db, f.HasSidecar).Run(ctx, albums, opt)
	slog.Info("strip-embedded", "result", res.String(), "dry_run", opt.DryRun, "compact_padding", opt.CompactPadding, "took", time.Since(start).Round(time.Millisecond))
	if err := ctx.Err(); err != nil {
		return err
	}
	if res.Errors > 0 {
		return fmt.Errorf("%d albums/tracks failed", res.Errors)
	}
	return nil
}
