# Commands & Queries

Global flags go before the command:

```sh
sleeve [-c config] [-v|-q] <command> [flags] [query]
```

- `-c PATH` — config file (default: `$SLEEVE_CONFIG` or `~/.config/sleeve/config.yaml`)
- `-v` — debug logging
- `-q` — warnings and errors only
- `--version` — print version and exit

Command flags may appear before or after query terms. Use `--` to end flag parsing explicitly.

## Commands

### `run`
Runs `scan`, `art`, and `lyrics` in sequence. Designed for cron or one-shot container runs. Fails only on systemic provider outages (≥5 errors and ≥10% failure rate) so isolated misses retry cleanly next run.

- `--full` — re-read unchanged audio files
- `--dry-run` — report art and lyrics actions without writing files

### `scan`
Walks the library, indexes new/changed files (matched by mtime and size), and drops vanished entries. Refuses to prune if the directory appears empty or more than `scan.prune_max_ratio` (default 50%) of tracks disappeared.

- `--full` — re-read unchanged audio files
- `--force-prune` — drop vanished items even past `prune_max_ratio`

### `art [query]`
Writes cover art (`art.filename`, default `cover.jpg`) into album folders that do not already have a sidecar. Skips albums with embedded art when `art.skip_embedded` is enabled, and skips folders holding multiple distinct albums.

- `--dry-run` — report without writing
- `--recheck` — ignore cached `notfound` misses
- `--url URL` — use a specific image URL for the single album matched by `query`

### `lyrics [query]`
Writes `.lrc` sidecars next to audio files via LRCLIB (exact match with track artist, primary artist, and album artist, followed by ranked search).

- `--dry-run` — report without writing
- `--recheck` — ignore cached misses and upgrade existing `plain` `.lrc` files to `synced` if available

### `tidy`
Plans and applies folder organization into:

```text
<Album Artist>/<Album> (<Year>)/[D-]NN - Title.ext
```

Also leans extra files down to audio, matching `.lrc` files, and one cover image per album (unless protected by `tidy.keep`). Folders containing multiple distinct albums are left untouched (`mixed_folder`). Always prints a dry-run plan unless `--apply` is passed.

- `--apply` — execute moves and deletions, writing a JSONL undo log
- `--undo FILE` — revert moves from an undo log in reverse order
- `--no-lean` — rename tracks and sidecars only; do not delete extra files
- `--max-releases N` — refuse to apply plans exceeding `N` releases (default: `tidy.max_releases`)
- `--settle DURATION` — skip folders modified more recently than this (default: `tidy.settle`)
- `--list` — print every move, deletion, and note

### `split [DIR]`
Without `DIR`, lists unsplit single-file (image + CUE) rips in the library. With `DIR`, cuts the rip into per-track FLAC files in a single streaming decode pass and verifies bit-exactness against the source PCM MD5 before moving the originals out of the library. Requires `ffmpeg` and `ffprobe`.

- `--cue FILE` — cue sheet inside `DIR` (default: the only `.cue`)
- `--encoding NAME` — cue encoding, e.g. `windows-1251`, `shift_jis` (default: UTF-8)
- `--artist`, `--album`, `--year` — override CUE metadata
- `--strip REGEX` — strip prefix/pattern from track titles (e.g. `'^[A-D]\d+\.\s*'`)
- `--cover FILE` — image inside `DIR` to convert as album cover
- `--originals DIR` — destination outside the library for the original image + cue
- `--dry-run` — show planned output paths without decoding

### `ls [query]`
Lists matching tracks (or albums with `-a`).

- `-a` — list albums instead of tracks
- `-f TEMPLATE` — output template using `$field` (default tracks: `$artist - $album - $title`; albums: `$albumartist - $album ($year)`)

### `stats [query]`
Prints track/album/artist counts, total size and duration, unreadable files, format breakdown, and art/lyrics status counts.

### `missing [query]`
Reports albums with missing discs or track-number gaps.

### `dupes [query]`
Reports duplicate tracks (matched by `mb_trackid`, otherwise normalized `artist` + `title` within 3 seconds of length) or duplicate albums (`-a`).

- `-a` — duplicate albums across folders
- `-k FIELDS` — comma-separated key fields (e.g. `-k artist,title`)

### `watch`
Runs continuously on an interval or on `POST /trigger`. See [Operations](operations.md).

- `--interval DURATION` — delay between passes
- `--listen ADDR` — bind HTTP server for `/healthz` and `POST /trigger`
- `--tidy` — tidy settled releases automatically

### `config` / `version`
`config` prints the effective YAML configuration with secrets redacted as `(set)`. `version` prints the build version.

---

## Query syntax

Terms are ANDed; `,` separates OR clauses. Substring and exact matches fold case and accents (`beyonce` matches `Beyoncé`).

| Syntax | Meaning | Example |
| --- | --- | --- |
| `word` | Substring of any default field | `radiohead` |
| `field:value` | Substring match | `artist:sigur` |
| `field:=value` | Exact match (`field:=` matches empty) | `format:=flac`, `genre:=` |
| `field::regex` | Regular expression | `title::^01` |
| `field:lo..hi` | Numeric range (`..hi` or `lo..`) | `year:2000..2010`, `bitrate:..192` |
| `^term`, `-term` | Negation | `^format:=mp3`, `-art_status:=found` |
| `a , b` | OR between clauses | `artist:muse , artist:blur year:1994..` |

Default fields:
- Tracks: `artist`, `albumartist`, `album`, `title`, `path`
- Albums: `albumartist`, `album`, `dir`

### Available fields

- **Tracks:** `id`, `path`, `dir`, `filename`, `ext`, `title`, `artist`, `albumartist`, `album`, `track`, `tracktotal`, `disc`, `disctotal`, `year`, `format`, `codec`, `length` (seconds), `time` (`M:SS`), `bitrate`, `samplerate`, `bitdepth`, `channels`, `size`, `mtime`, `images`/`art`, `error`, `lyrics_status`, `lyrics`, `mb_trackid`, `mb_releasetrackid`, `mb_albumid`, `mb_releasegroupid`, `mb_artistid`, `mb_albumartistid`, or any raw tag name (e.g. `genre`, `label`, `isrc`).
- **Albums:** `dir`/`path`, `albumartist`/`artist`, `album`, `year`, `tracks`, `art_status`, `art_source`, `art_url`, `embedded`, `mixed`, `format`, `length`, `size`, plus any track field (from the album's first track).
