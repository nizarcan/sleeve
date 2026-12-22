# Operations

## Watch mode

`sleeve watch` keeps the index, folder layout, art, lyrics, and Navidrome in sync:

1. Runs an incremental scan (reading only `path, mtime, size` from SQLite when idle — zero tag decoding).
2. If `--tidy` / `watch.tidy` is enabled and changes arrived (or earlier releases were still settling), moves up to `tidy.max_releases` settled releases per pass and cleans extras.
3. Runs `art` and `lyrics` whenever files changed/moved, or every `watch.maintenance` interval to retry expired misses.
4. Triggers a Navidrome quick scan when new files arrived.

### HTTP endpoints (`--listen`)

When `watch.listen` is set (prefer `127.0.0.1:8080` or an internal container network):

- `GET /healthz` — returns `200 ok` when healthy, or `503` if no pass has completed recently or an active pass appears stuck.
- `POST /trigger` — wakes the watcher immediately (`202 Accepted`), useful as a webhook from download clients.

### Docker Compose example

```yaml
services:
  sleeve:
    image: ghcr.io/nizarcan/sleeve:latest
    command: ["watch", "--tidy", "--listen", ":8080"]
    environment:
      SLEEVE_DIRECTORY: /music
      SLEEVE_LIBRARY: /state/sleeve.db
      SLEEVE_NAVIDROME_PASSWORD: ${NAVIDROME_PASSWORD}
    volumes:
      - /srv/music:/music
      - ./sleeve-state:/state
      - ./config.yaml:/config.yaml:ro
    entrypoint: ["sleeve", "-c", "/config.yaml"]
    healthcheck:
      test: ["CMD", "wget", "-qO-", "http://127.0.0.1:8080/healthz"]
      interval: 30s
      timeout: 5s
      retries: 3
```

## Navidrome scan alignment

When `navidrome.url` is configured, `tidy --apply` and `tidy --undo` bracket file moves between two quick scans:

1. Wait for any in-flight scan, then run a quick scan so Navidrome knows the old paths.
2. Execute the moves (topologically ordered with temp staging for swaps/case-only renames) and flush the sleeve SQLite index.
3. Run a second quick scan so Navidrome sees old + new paths in the same pass and re-links tracks without losing play counts, ratings, or playlists.

## Tidy safety, settle window, and hooks

- **Settle window (`tidy.settle`):** Folders modified more recently than `settle` are assumed to still be copying and are held back until quiet. Sleeve tracks its own directory mtimes so its own work does not re-trigger the window.
- **Mixed folders:** Directories containing tracks from more than one album are skipped (`mixed_folder`) rather than merged.
- **Undo logs:** Every `--apply` writes `<library-dir>/tidy/undo-<timestamp>-*.jsonl` recording each rename. Revert with `sleeve tidy --undo <file>`.
- **Hooks (`tidy.hook`):** Executed via `/bin/sh -c` after moves succeed, with `SLEEVE_EVENT=tidy`, `SLEEVE_DIRECTORY`, and JSON on stdin:
  ```json
  {
    "event": "tidy",
    "root": "/music",
    "releases": [
      { "source": "Inbox/Artist - Album [FLAC]", "dest": "Artist/Album (2024)", "files": 12 }
    ]
  }
  ```

## Stripping embedded artwork (`sleeve strip-embedded`)

Albums that `art` leaves alone because every track embeds the same cover (see `art.skip_embedded`) can be converted to one sidecar manually:

```sh
sleeve strip-embedded 'album:Example Album'                              # dry run: print the plan
sleeve strip-embedded --apply 'album:Example Album'                      # write cover.jpg and compact art
sleeve strip-embedded --compact-padding --apply 'album:Example Album'    # also repair padding-only tracks
```

- **Manual only:** never triggered by `watch`, `run`, `scan`, `art`, or any config key.
- **Safe ordering:** an existing sidecar is kept byte-for-byte. When an album has none, the first embedded image is validated and bounded using the `art` settings and written atomically with `art.filename` before any track is touched. If extraction/preparation/write fails, no audio file in that album is modified; if no track embeds art, the album is skipped (unless `--compact-padding` is explicitly used on an album with a sidecar).
- **Real compaction:** audio streams/payloads are never re-encoded; FLAC removes `PICTURE` and `PADDING` blocks while preserving other blocks and audio frames byte-for-byte (and also compacts nonstandard leading ID3v2 prefixes before `fLaC`, removing `APIC`/`PIC` and padding while preserving non-art ID3 frames); MP3 removes ID3v2 `APIC`/`PIC` frames and trims ID3v2 padding while preserving other frames and audio bytes; M4A/MP4 removes `covr` and `free`/`skip` padding and updates `stco`/`co64` offsets when needed while preserving `mdat` payload bytes. Each rewrite uses a same-directory temp file with periodic fsync (every 8 MiB to bound dirty page cache in small containers) + rename, preserves mode/ownership where practical, verifies tags/images with taglib (plus leading ID3v2 artwork on FLAC), and fails leaving the file untouched for corrupt/unsupported layouts. Supported formats are FLAC (including leading ID3v2 prefixes), MP3 (ID3v2), and M4A/MP4.
- **Padding repair (`--compact-padding`):** normal mode only affects tracks with embedded images. Pass `--compact-padding` (with `--apply` to write) to compact tracks that already lack images. Those no-image tracks are only touched when the album has a sidecar (existing, or extracted in the same run from an album with embedded art); albums with neither embedded art nor a sidecar are skipped. Dry-run predicts exact reclaimed bytes and is idempotent.
- **Index and counts:** rewritten tracks have their SQLite `mtime`, `size`, and `images` updated immediately so a scan is not required; album art status catches up on the next `art`/`run`/`watch` pass. The command is idempotent and logs a summary with `albums`, `existing_sidecar`, `extracted`, `tracks`, `compacted`, `images`, `image_bytes`, `reclaimed_bytes`, `skipped`, and `errors`; `reclaimed_bytes` is the exact audio-file size reduction (cover sidecars excluded) and matches between dry run and apply.

## CUE splitting (`sleeve split`)

Single-file lossless rips (`.flac`, `.wav`, `.ape`, `.wv`, `.tta`, `.aiff`) with a `.cue` sheet are skipped by `tidy` lean so they are never broken. To split one:

1. `sleeve split` lists unsplit rips.
2. `sleeve split <dir> --originals /originals` decodes the source once to raw `s32le` PCM, hashes the stream in-flight, pipes sample-exact track slices into parallel FLAC encoders, and verifies that:
   - the concatenated decoded PCM MD5 of all output tracks equals the source PCM MD5 bit-for-bit, and
   - every output track preserves the source bit depth.
3. Only after verification passes are the new tracks moved into `<Album Artist>/<Album> (<Year>)` and the originals moved to `--originals` (cross-device safe).
