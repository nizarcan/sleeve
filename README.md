# sleeve

Fast, reliable music library maintenance: an incremental tag index, cover art and synced lyrics sidecars, safe layout tidying, PCM-verified CUE splitting, and beets-style queries. **Never modifies audio files.**

## Install

```sh
# Homebrew (macOS / Linux)
brew install nizarcan/tap/sleeve

# Docker (slim: scan/art/lyrics/tidy/watch)
docker run -v /music:/music -v sleeve:/state ghcr.io/nizarcan/sleeve

# Docker (full: includes ffmpeg for `sleeve split`)
docker run -v /music:/music -v sleeve:/state ghcr.io/nizarcan/sleeve:latest-full

# From source (pure Go, CGO_ENABLED=0)
go install github.com/nizarcan/sleeve@latest
```

## Commands

Run `sleeve help` or `sleeve <command> -h` for full flag details. Flags may be placed before or after query arguments.

| Command | Description |
| --- | --- |
| `run` | Incremental `scan`, then `art`, then `lyrics` (ideal for cron/nightly jobs) |
| `watch` | Long-running daemon: scans for changes, optionally tidies settled releases (`--tidy`), fetches art/lyrics, and triggers Navidrome scans; optional `/healthz` and `POST /trigger` HTTP server |
| `scan` | Index new/changed audio files and prune vanished ones (with `prune_max_ratio` mount-safety guard) |
| `art` | Fetch and write `cover.jpg` sidecars from local artwork, Cover Art Archive, MusicBrainz, Deezer, iTunes, Fanart.tv, and Last.fm |
| `lyrics` | Fetch synced (or plain) `.lrc` sidecars from LRCLIB (`--recheck` also upgrades plain `.lrc` files to synced when available) |
| `tidy` | Dry-run plan to organize releases into `<Album Artist>/<Album> (<Year>)/[D-]NN - Title.ext` and lean extras (`--apply` to execute with JSONL undo log, `--undo FILE` to revert) |
| `split` | Split single-file image+CUE rips into per-track FLACs in a single streaming decode pass, verified bit-for-bit via decoded PCM MD5 |
| `ls` | List tracks or albums (`-a`) with custom `-f` templates |
| `stats` | Library totals, formats, and art/lyrics coverage |
| `missing` | Report albums with missing discs or track-number gaps |
| `dupes` | Report duplicate tracks (by MusicBrainz ID or artist/title/duration within 3s) or duplicate albums (`-a`) |
| `config` | Print effective configuration (secrets redacted) |

## Query Syntax

Queries are accent- and case-insensitive:

- `word` — substring match on default fields (e.g. `beyonce` matches `Beyoncé`)
- `field:value` — substring match (`artist:muse`)
- `field:=value` — exact match (`genre:=` matches empty)
- `field::regex` — regular expression (`title::^Do I`)
- `field:lo..hi` — numeric range (`year:2010..2020`, `bitrate:..192`, `length:300..`)
- `^term` or `-term` — negation (`^format:=mp3`)
- `clause1 , clause2` — OR between ANDed clauses (`artist:muse , artist:blur year:1990..1999`)

## Configuration

Loaded from `-c`, `$SLEEVE_CONFIG`, or `~/.config/sleeve/config.yaml`. Unknown keys fail fast to catch typos.

```yaml
directory: /music
library: /state/sleeve.db
database_mode: local   # "local" (WAL, fast) or "nfs" (rollback journal, NFS-safe)
workers: 4

art:
  filename: cover.jpg
  max_width: 1200
  min_width: 300
  quality: 90
  skip_embedded: true
  lastfm_key: ${SLEEVE_LASTFM_KEY}
  fanarttv_key: ${SLEEVE_FANARTTV_KEY}

lyrics:
  plain: true
  skip_embedded: synced # synced | any | none

tidy:
  max_releases: 40
  settle: 2m
  keep: ["*.pdf"]
  hook: ""

split:
  originals: /originals # must be outside `directory`

navidrome:
  url: http://navidrome:4533
  user: admin
  password: ${SLEEVE_NAVIDROME_PASSWORD}

watch:
  interval: 1m
  maintenance: 1h
  listen: 127.0.0.1:8080
  tidy: false
```

### Environment Variables

- `SLEEVE_CONFIG` — config file path
- `SLEEVE_DIRECTORY` — overrides `directory`
- `SLEEVE_LIBRARY` — overrides `library`
- `SLEEVE_DATABASE_MODE` — overrides `database_mode` (`local` or `nfs`)
- `SLEEVE_LASTFM_KEY` — overrides `art.lastfm_key`
- `SLEEVE_FANARTTV_KEY` — overrides `art.fanarttv_key`
- `SLEEVE_NAVIDROME_PASSWORD` — overrides `navidrome.password`
