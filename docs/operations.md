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

## CUE splitting (`sleeve split`)

Single-file lossless rips (`.flac`, `.wav`, `.ape`, `.wv`, `.tta`, `.aiff`) with a `.cue` sheet are skipped by `tidy` lean so they are never broken. To split one:

1. `sleeve split` lists unsplit rips.
2. `sleeve split <dir> --originals /originals` decodes the source once to raw `s32le` PCM, hashes the stream in-flight, pipes sample-exact track slices into parallel FLAC encoders, and verifies that:
   - the concatenated decoded PCM MD5 of all output tracks equals the source PCM MD5 bit-for-bit, and
   - every output track preserves the source bit depth.
3. Only after verification passes are the new tracks moved into `<Album Artist>/<Album> (<Year>)` and the originals moved to `--originals` (cross-device safe).
