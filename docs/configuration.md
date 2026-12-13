# Configuration

Sleeve reads `-c`, `$SLEEVE_CONFIG`, or `~/.config/sleeve/config.yaml` (respecting `$XDG_CONFIG_HOME`). Unknown fields fail validation immediately so typos are never silently ignored.

## Full reference (with defaults)

```yaml
# Required (or set SLEEVE_DIRECTORY).
directory: /music

# SQLite index path (default: $XDG_DATA_HOME/sleeve/sleeve.db).
library: ~/.local/share/sleeve/sleeve.db

# "local" uses WAL + synchronous=NORMAL (fast on local SSD / Docker volumes).
# "nfs" uses rollback journal (DELETE) + synchronous=FULL (safe on NFS mounts).
database_mode: local

# Concurrent workers for scanning, art, and lyrics (default: CPU count).
workers: 4

scan:
  extensions: [mp3, flac, m4a, mp4, m4b, aac, alac, ogg, oga, opus, wav, aif, aiff, wma, ape, wv, mpc, dsf, dff]
  ignore: [".*", "@eaDir", "#recycle", "lost+found"]
  disc_folder: '(?i)^(cd|dis[ck]|side)[\s._#-]*\d+\b'
  prune_max_ratio: 0.5

http:
  user_agent: "sleeve/{version} ( https://github.com/nizarcan/sleeve )"
  timeout: 30s
  retries: 3
  global:
    rate: 20
    burst: 5
    concurrency: 8
  providers:
    lrclib:          { rate: 1.25, burst: 5, concurrency: 1 }
    musicbrainz:     { rate: 0.9,  burst: 1, concurrency: 1 }
    coverartarchive: { rate: 2,    burst: 2 }
    deezer:          { rate: 5,    burst: 5 }
    itunes:          { rate: 0.3,  burst: 1, concurrency: 1 }
    lastfm:          { rate: 2,    burst: 2 }
    fanarttv:        { rate: 2,    burst: 2 }
    url:             { rate: 1,    burst: 1 }

art:
  sources: [filesystem, coverartarchive, musicbrainz, deezer, itunes, fanarttv, lastfm]
  filename: cover.jpg
  names: [cover, folder, front]
  local_pattern: '(?i)\b(cover|front|folder|album|art)\b'
  max_width: 1200
  min_width: 300
  quality: 90
  skip_embedded: true
  recheck_days: 7
  similarity: 0.9
  lastfm_key: ""
  fanarttv_key: ""

lyrics:
  plain: true
  skip_embedded: synced # synced | any | none
  recheck_days: 7
  duration_tolerance: 2
  similarity: 0.85

tidy:
  keep: []              # globs (relative path or base name) lean never deletes
  max_releases: 40
  settle: 2m
  hook: ""              # shell command receiving JSON moves on stdin

split:
  originals: ""         # must be outside `directory`

navidrome:
  url: ""
  user: ""
  password: ""

watch:
  interval: 1m
  maintenance: 1h
  listen: ""            # e.g. "127.0.0.1:8080"
  tidy: false
```

## Secrets and environment variables

Path and credential fields (`directory`, `library`, `split.originals`, `navidrome.*`, `art.lastfm_key`, `art.fanarttv_key`) support `${VAR}` (or a whole-value `$VAR`) expansion after YAML parsing. Regexes, passwords with literal `$`, and `tidy.hook` shell variables are left untouched.

Dedicated environment overrides:

| Variable | Overrides |
| --- | --- |
| `SLEEVE_CONFIG` | Config file path |
| `SLEEVE_DIRECTORY` | `directory` |
| `SLEEVE_LIBRARY` | `library` |
| `SLEEVE_DATABASE_MODE` | `database_mode` (`local` or `nfs`) |
| `SLEEVE_LASTFM_KEY` | `art.lastfm_key` (when unset in config) |
| `SLEEVE_FANARTTV_KEY` | `art.fanarttv_key` (when unset in config) |
| `SLEEVE_NAVIDROME_PASSWORD` | `navidrome.password` (when unset in config) |

## Storage mode (`local` vs `nfs`)

- **`local` (default):** Uses SQLite WAL mode with `synchronous=NORMAL`. Best choice for local disks and standard Docker volumes.
- **`nfs`:** Uses a rollback journal (`DELETE`) with `synchronous=FULL` and a single connection. Use this if `library` itself sits on an NFS/network share (SQLite WAL requires shared-memory locking that breaks on NFS).
