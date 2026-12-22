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

### `strip-embedded [query]`
Manually extracts missing cover sidecars and compacts embedded artwork/metadata padding out of audio files. Default is a dry run that reads and validates everything (including predicted file-size reductions) but writes nothing; pass `--apply` to act. Query defaults to album fields (`albumartist`, `album`, `dir`); with no query it processes every album. It is never run by `run`, `watch`, `scan`, `art`, or config.

Per matching album:

- Resolves sidecars with the same names/pattern as `art` (`art.names`, `art.filename`). An existing sidecar is left completely untouched (never re-downloaded or overwritten); embedded art is still stripped from the album's tracks.
- If no sidecar exists, reads the first embedded image from a track that has one, validates/prepares it through `art.min_width`, `art.max_width`, and `art.quality`, and atomically writes `art.filename` only if it is still absent. If the album has no embedded image it is skipped; if validation, preparation, or the sidecar write fails, the album is reported as an error and none of its audio files are stripped.
- Strips every embedded image from each affected track without re-encoding the audio stream, and actually compacts the container metadata so the file shrinks:
  - **FLAC:** removes all `PICTURE` and `PADDING` metadata blocks, preserves every other metadata block byte-for-byte in order, updates the last-block flag, and copies audio frames byte-for-byte unchanged. Nonstandard leading ID3v2 tag prefixes before `fLaC` are detected and rewritten in the same atomic pass: `APIC`/`PIC` frames and ID3 padding are removed, non-art ID3v2 frames are preserved byte-for-byte, malformed/unsupported prefixes leave the file untouched with an error, and APIC artwork is counted/removed even when TagLib does not report it as FLAC picture art.
  - **MP3:** parses ID3v2.2/v2.3/v2.4 tags, removes all `APIC`/`PIC` frames and tag padding, preserves all other frames byte-for-byte (including footer flags where present), and copies the audio payload byte-for-byte. Unsupported/corrupt tags or flags leave the file untouched with an error.
  - **M4A/MP4:** removes `covr` artwork and reclaims `free`/`skip` padding inside `moov`/`meta`/`udta` (and at the top level), adjusts `stco`/`co64` chunk offsets when removals shift `mdat`, and preserves `mdat` payloads and all non-art tags byte-for-byte. Unsupported layouts (e.g., fragmented `moof`/`mvex`, index boxes, malformed offsets) fail and leave the file untouched.
  - Other formats are reported as unsupported errors and left untouched.
- Rewrites use a temp file in the same directory with fsync and rename (preserving mode and ownership where practical), syncing every 8 MiB written so dirty page cache stays bounded in small containers. Tags are read before and after and verified unchanged; embedded images are verified gone. An existing or extracted sidecar remains in place if a track rewrite fails.
- Refreshes indexed `mtime`/`size`/`images` for rewritten tracks so the next scan sees them as current; album art state is refreshed by the next `art`/`run`/`watch` pass.
- Continues across per-album and per-track errors, then exits nonzero if any failures occurred. Idempotent: rerunning reports no changes.

Padding repair with `--compact-padding`:

- Normal mode only touches tracks that actually have embedded images. With `--compact-padding`, tracks that already have no embedded images are also compacted (FLAC `PADDING` blocks, MP3 ID3v2 padding, M4A empty `covr` plus `free`/`skip` boxes).
- No-image tracks are compacted only when their album has a sidecar: an existing sidecar, or one extracted in the same run for an album that has embedded art. Albums with neither a sidecar nor embedded art are skipped and left untouched.
- Like all operations here it is dry-run by default; `--compact-padding --apply` modifies files. It is idempotent and reports `compacted` tracks and `reclaimed_bytes` so dry-run totals can be checked against actual size reduction.

Dry-run logs the planned per-album actions (`strip-embedded would extract`/`would strip`/`would compact`) and a summary with `albums`, `existing_sidecar`, `extracted`, `tracks`, `compacted`, `images`, `image_bytes`, `reclaimed_bytes`, `skipped`, and `errors` counts; apply logs the same summary with `dry_run=false`. `image_bytes` is embedded image payload read; `reclaimed_bytes` is the exact file-size reduction across rewritten audio files (predicted in dry run, actual after apply; cover sidecars are not counted).

- `--apply` — extract missing sidecars and compact embedded artwork/metadata
- `--dry-run` — explicit dry run (the default); cannot be combined with `--apply`
- `--compact-padding` — also compact metadata padding/free on tracks without embedded images (requires a sidecar for those albums)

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
