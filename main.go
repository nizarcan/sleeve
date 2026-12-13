package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/nizarcan/sleeve/internal/art"
	"github.com/nizarcan/sleeve/internal/config"
	"github.com/nizarcan/sleeve/internal/httpx"
	"github.com/nizarcan/sleeve/internal/library"
	"github.com/nizarcan/sleeve/internal/lyrics"
	"github.com/nizarcan/sleeve/internal/query"
	"github.com/nizarcan/sleeve/internal/scan"
)

var version = "dev"

const usage = `usage: sleeve [-c config] [-v|-q] <command> [flags] [query]

config: -c, $SLEEVE_CONFIG or ~/.config/sleeve/config.yaml;
        $SLEEVE_DIRECTORY and $SLEEVE_LIBRARY override directory and library

commands:
  run      scan, then art, then lyrics (the nightly job)
  watch    keep running: index changes, optionally tidy settled releases
           (--tidy), fetch art and lyrics, trigger Navidrome scans
  scan     index new and changed files, drop vanished ones
  art      write cover art for albums that have none
  lyrics   write .lrc lyrics next to tracks that have none
  tidy     rename into <Album Artist>/<Album> (<Year>)/NN - Title, drop extras
           (dry run; --apply to act, --undo FILE to revert)
  split    split a single-file rip by its cue sheet (needs ffmpeg);
           without DIR, list unsplit rips
  ls       list items (-a albums) with -f '$albumartist - $album'
  stats    library summary
  missing  albums with gaps in their track numbers
  dupes    duplicate tracks (-a albums)
  config   print the effective configuration
  version  print the version

query: word, field:value, field:=exact, field::regex, field:1..9, ^negated
`

type app struct {
	ours         map[string]time.Time // folder mtimes after our own changes
	cfg          *config.Config
	db           *library.DB
	disc         *regexp.Regexp
	http         *httpx.Client
	artEndpoints art.Endpoints
	lyricsURL    string
}

func main() {
	os.Exit(run())
}

func run() int {
	global := flag.NewFlagSet("sleeve", flag.ContinueOnError)
	global.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	cfgPath := global.String("c", os.Getenv("SLEEVE_CONFIG"), "config file")
	verbose := global.Bool("v", false, "debug logging")
	quiet := global.Bool("q", false, "warnings and errors only")
	showVersion := global.Bool("version", false, "print version")
	if err := global.Parse(os.Args[1:]); err != nil {
		return 2
	}
	if *showVersion || global.Arg(0) == "version" {
		fmt.Println(version)
		return 0
	}
	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	} else if *quiet {
		level = slog.LevelWarn
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

	args := global.Args()
	if len(args) == 0 {
		global.Usage()
		return 2
	}
	cmd, args := args[0], args[1:]
	if cmd == "help" {
		fmt.Print(usage)
		return 0
	}
	commands := map[string]func(context.Context, *app, []string) error{
		"run": cmdRun, "scan": cmdScan, "art": cmdArt, "lyrics": cmdLyrics,
		"ls": cmdList, "stats": cmdStats, "missing": cmdMissing, "dupes": cmdDupes,
		"tidy": cmdTidy, "split": cmdSplit, "watch": cmdWatch,
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		slog.Error("config", "err", err)
		return 2
	}
	if cmd == "config" {
		shown := *cfg
		for _, k := range []*string{&shown.Art.LastFMKey, &shown.Art.FanartKey, &shown.Navidrome.Password} {
			if *k != "" {
				*k = "(set)"
			}
		}
		out, _ := yaml.Marshal(&shown)
		os.Stdout.Write(out)
		return 0
	}
	fn := commands[cmd]
	if fn == nil {
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		global.Usage()
		return 2
	}
	disc, err := regexp.Compile(cfg.Scan.DiscFolder)
	if err != nil {
		slog.Error("scan.disc_folder", "err", err)
		return 2
	}
	db, err := library.Open(cfg.Library)
	if err != nil {
		slog.Error("library", "err", err)
		return 1
	}
	defer db.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a := &app{cfg: cfg, db: db, disc: disc, http: httpx.New(cfg.HTTP, version)}
	if err := fn(ctx, a, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 2
		}
		slog.Error(cmd, "err", err)
		return 1
	}
	return 0
}

func flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: sleeve %s [flags] [query]\n", name)
		fs.PrintDefaults()
	}
	return fs
}

var (
	itemDefaults  = []string{"artist", "albumartist", "album", "title", "path"}
	albumDefaults = []string{"albumartist", "album", "dir"}
)

func (a *app) load() ([]*library.Item, []*library.Album, error) {
	items, albums, err := a.db.Load(a.disc)
	if err != nil {
		return nil, nil, err
	}
	return items, albums, nil
}

func cmdRun(ctx context.Context, a *app, args []string) error {
	fs := flags("run")
	full := fs.Bool("full", false, "re-read unchanged files")
	dry := fs.Bool("dry-run", false, "report art/lyrics without writing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var failed []string
	if err := doScan(ctx, a, scan.Options{Full: *full}); err != nil {
		if ctx.Err() != nil {
			return err
		}
		slog.Error("scan", "err", err)
		failed = append(failed, "scan")
	}
	_, albums, err := a.load()
	if err != nil {
		return err
	}
	if r, err := doArt(ctx, a, albums, art.Options{DryRun: *dry}); err != nil {
		slog.Error("art", "err", err)
		failed = append(failed, "art")
	} else if systemic(r.Errors, r.Attempted()) {
		failed = append(failed, "art")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	items, _, err := a.load()
	if err != nil {
		return err
	}
	if r := doLyrics(ctx, a, items, lyrics.Options{DryRun: *dry}); systemic(r.Errors, r.Attempted()) {
		failed = append(failed, "lyrics")
	}
	slog.Info("http", "requests", a.http.Counts())
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(failed) > 0 {
		return fmt.Errorf("failed steps: %s", strings.Join(failed, ", "))
	}
	return nil
}

// systemic reports errors that point at an outage rather than a few bad
// items; isolated failures are retried on the next run and do not fail it.
func systemic(errors, attempted int) bool {
	return errors >= 5 && errors*10 >= attempted
}

func doScan(ctx context.Context, a *app, opt scan.Options) error {
	start := time.Now()
	res, err := scan.Run(ctx, a.cfg, a.db, opt)
	slog.Info("scan", "result", res.String(), "took", time.Since(start).Round(time.Millisecond))
	if err != nil {
		return err
	}
	_, albums, err := a.load()
	if err != nil {
		return err
	}
	if n, err := a.db.PruneAlbumStates(albums); err != nil {
		return err
	} else if n > 0 {
		slog.Debug("pruned album state", "count", n)
	}
	return nil
}

func cmdScan(ctx context.Context, a *app, args []string) error {
	fs := flags("scan")
	full := fs.Bool("full", false, "re-read unchanged files")
	force := fs.Bool("force-prune", false, "drop vanished items even past prune_max_ratio")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return doScan(ctx, a, scan.Options{Full: *full, ForcePrune: *force})
}

func doArt(ctx context.Context, a *app, albums []*library.Album, opt art.Options) (art.Result, error) {
	f, err := art.New(a.cfg, a.http, a.db)
	if err != nil {
		return art.Result{}, err
	}
	if a.artEndpoints != (art.Endpoints{}) {
		f.Endpoints = a.artEndpoints
	}
	start := time.Now()
	res := f.Run(ctx, albums, opt, a.cfg.Workers)
	slog.Info("art", "result", res.String(), "took", time.Since(start).Round(time.Millisecond))
	return res, nil
}

func cmdArt(ctx context.Context, a *app, args []string) error {
	fs := flags("art")
	dry := fs.Bool("dry-run", false, "report without writing")
	recheck := fs.Bool("recheck", false, "ignore cached misses")
	u := fs.String("url", "", "use this image for the single matching album")
	if err := fs.Parse(args); err != nil {
		return err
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
	if *u != "" && len(albums) != 1 {
		return fmt.Errorf("--url needs a query matching exactly one album, got %d", len(albums))
	}
	res, err := doArt(ctx, a, albums, art.Options{DryRun: *dry, Recheck: *recheck, URL: *u})
	slog.Debug("http", "requests", a.http.Counts())
	if err == nil && res.Errors > 0 {
		err = fmt.Errorf("%d albums failed", res.Errors)
	}
	return err
}

func doLyrics(ctx context.Context, a *app, items []*library.Item, opt lyrics.Options) lyrics.Result {
	f := lyrics.New(a.cfg, a.http, a.db)
	if a.lyricsURL != "" {
		f.BaseURL = a.lyricsURL
	}
	start := time.Now()
	res := f.Run(ctx, items, opt, a.cfg.Workers)
	slog.Info("lyrics", "result", res.String(), "took", time.Since(start).Round(time.Millisecond))
	return res
}

func cmdLyrics(ctx context.Context, a *app, args []string) error {
	fs := flags("lyrics")
	dry := fs.Bool("dry-run", false, "report without writing")
	recheck := fs.Bool("recheck", false, "ignore cached misses")
	if err := fs.Parse(args); err != nil {
		return err
	}
	q, err := query.Parse(fs.Args(), itemDefaults...)
	if err != nil {
		return err
	}
	items, _, err := a.load()
	if err != nil {
		return err
	}
	res := doLyrics(ctx, a, query.Filter(q, items), lyrics.Options{DryRun: *dry, Recheck: *recheck})
	slog.Debug("http", "requests", a.http.Counts())
	if res.Errors > 0 {
		return fmt.Errorf("%d tracks failed", res.Errors)
	}
	return nil
}
