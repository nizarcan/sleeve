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
	"github.com/nizarcan/sleeve/internal/navidrome"
	"github.com/nizarcan/sleeve/internal/query"
	"github.com/nizarcan/sleeve/internal/scan"
)

var version = "dev"

const usage = `usage: sleeve [-c config] [-v|-q] <command> [flags] [query]

config: -c, $SLEEVE_CONFIG or ~/.config/sleeve/config.yaml;
        $SLEEVE_DIRECTORY, $SLEEVE_LIBRARY and $SLEEVE_DATABASE_MODE override defaults

commands:
  run      scan, then art, then lyrics (the nightly job)
  watch    keep running: index changes, optionally tidy settled releases
           (--tidy), fetch art and lyrics, trigger Navidrome scans
  scan     index new and changed files, drop vanished ones
  art      write cover art for albums that have none
  lyrics   write .lrc lyrics next to tracks that have none
  tidy     rename into <Album Artist>/<Album> (<Year>)/NN - Title, drop extras
           (dry run; --apply to act, --undo FILE to revert)
  strip-embedded
           write a missing cover.jpg from embedded art, compact metadata to
           remove embedded images and padding (dry run; --apply to act;
           --compact-padding also compacts tracks that already lack images)
  split    split a single-file rip by its cue sheet (needs ffmpeg);
           without DIR, list unsplit rips
  ls       list items (-a albums) with -f '$albumartist - $album'
  stats    library summary
  missing  albums with gaps in their track numbers
  dupes    duplicate tracks (-a albums)
  config   print the effective configuration
  version  print the version

query: word, field:value, field:=exact, field::regex, field:1..9, ^negated, a , b (OR)
`

type app struct {
	ours          map[string]time.Time // folder mtimes after our own changes
	cfg           *config.Config
	db            *library.DB
	disc          *regexp.Regexp
	http          *httpx.Client
	nd            *navidrome.Client
	navidromePoll time.Duration
	artEndpoints  art.Endpoints
	lyricsURL     string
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
		"tidy": cmdTidy, "strip-embedded": cmdStripEmbedded, "split": cmdSplit, "watch": cmdWatch,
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
		out, err := yaml.Marshal(&shown)
		if err != nil {
			slog.Error("config", "err", err)
			return 1
		}
		if _, err := os.Stdout.Write(out); err != nil {
			slog.Error("config", "err", err)
			return 1
		}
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
	db, err := library.OpenMode(cfg.Library, cfg.DatabaseMode)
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

// parseFlags parses flags appearing anywhere in args (before "--"), while
// preserving single-dash negated query terms (like "-album:=am") that are not
// defined flags on fs. Unknown "--long" flags are still passed to fs.Parse so
// typos like "--dryrun" fail loudly instead of silently executing live.
func parseFlags(fs *flag.FlagSet, args []string) error {
	type boolFlag interface {
		IsBoolFlag() bool
	}
	defined := map[string]bool{} // flag name -> isBool
	fs.VisitAll(func(f *flag.Flag) {
		bf, ok := f.Value.(boolFlag)
		defined[f.Name] = ok && bf.IsBoolFlag()
	})

	var flagArgs, posArgs []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if len(arg) > 1 && arg[0] == '-' {
			isLong := strings.HasPrefix(arg, "--")
			trimmed := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
			name, _, hasEq := strings.Cut(trimmed, "=")
			isBool, known := defined[name]
			if known || name == "h" || name == "help" || isLong {
				flagArgs = append(flagArgs, arg)
				if known && !isBool && !hasEq && i+1 < len(args) {
					i++
					flagArgs = append(flagArgs, args[i])
				}
				continue
			}
		}
		posArgs = append(posArgs, arg)
	}
	combined := flagArgs
	if len(posArgs) > 0 {
		combined = append(combined, "--")
		combined = append(combined, posArgs...)
	}
	return fs.Parse(combined)
}

var (
	itemDefaults  = []string{"artist", "albumartist", "album", "title", "path"}
	albumDefaults = []string{"albumartist", "album", "dir"}
)

func (a *app) load() ([]*library.Item, []*library.Album, error) {
	return a.db.Load(a.disc)
}

func cmdRun(ctx context.Context, a *app, args []string) error {
	fs := flags("run")
	full := fs.Bool("full", false, "re-read unchanged files")
	dry := fs.Bool("dry-run", false, "report art/lyrics without writing")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	var failed []string
	items, albums, err := doScanLoad(ctx, a, scan.Options{Full: *full})
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		slog.Error("scan", "err", err)
		failed = append(failed, "scan")
	}
	if items == nil {
		items, albums, err = a.load()
		if err != nil {
			return err
		}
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
	// doArt never modifies the items table, so reuse the already-loaded items.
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
	_, _, err := doScanLoad(ctx, a, opt)
	return err
}

// doScanLoad runs an incremental scan and, when tracks were removed or updated,
// loads the library once to prune stale album state — returning the loaded
// snapshot so callers (like cmdRun) avoid reloading SQLite.
func doScanLoad(ctx context.Context, a *app, opt scan.Options) ([]*library.Item, []*library.Album, error) {
	start := time.Now()
	res, err := scan.Run(ctx, a.cfg, a.db, opt)
	slog.Info("scan", "result", res.String(), "took", time.Since(start).Round(time.Millisecond))
	if err != nil {
		return nil, nil, err
	}
	if res.Removed == 0 && res.Updated == 0 {
		return nil, nil, nil
	}
	items, albums, err := a.load()
	if err != nil {
		return nil, nil, err
	}
	if n, err := a.db.PruneAlbumStates(albums); err != nil {
		return items, albums, err
	} else if n > 0 {
		slog.Debug("pruned album state", "count", n)
	}
	return items, albums, nil
}

func cmdScan(ctx context.Context, a *app, args []string) error {
	fs := flags("scan")
	full := fs.Bool("full", false, "re-read unchanged files")
	force := fs.Bool("force-prune", false, "drop vanished items even past prune_max_ratio")
	if err := parseFlags(fs, args); err != nil {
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
	if err := parseFlags(fs, args); err != nil {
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
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	q, err := query.Parse(fs.Args(), itemDefaults...)
	if err != nil {
		return err
	}
	items, err := a.db.Items()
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
