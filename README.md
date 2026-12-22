# sleeve

Music library maintenance for people who do not want a tool rewriting their audio files.

Sleeve keeps an incremental SQLite index of your tags, writes cover art and synced `.lrc` sidecars, organizes releases into a clean folder layout, splits single-file CUE rips with PCM verification, and answers beets-style queries. Audio streams are never re-encoded. The only opt-in metadata edit is the manual `strip-embedded --apply` command, which removes redundant embedded cover art and compacts metadata padding once a sidecar exists (or repairs padding with `--compact-padding`), including nonstandard leading ID3v2 artwork on FLAC files.

```sh
brew install nizarcan/tap/sleeve
```

```sh
docker run -v /music:/music -v sleeve:/state ghcr.io/nizarcan/sleeve
docker run -v /music:/music -v sleeve:/state ghcr.io/nizarcan/sleeve:latest-full # with ffmpeg for split
```

## Quick start

```sh
# Nightly pass: incremental scan, cover art, synced lyrics
SLEEVE_DIRECTORY=/music sleeve run

# Query the library (accent-insensitive; "," is OR)
sleeve ls -a year:1990..1999 format:flac
sleeve ls artist:beyonce , artist:radiohead -f '$artist - $title ($time)'
sleeve missing
sleeve dupes -a

# Preview and apply folder layout + cleanup (aligned to Navidrome scans if configured)
sleeve tidy
sleeve tidy --apply
sleeve tidy --undo /state/tidy/undo-20260101T000000Z-1234.jsonl

# Strip embedded cover art and reclaim metadata padding (manual, dry run by default)
sleeve strip-embedded
sleeve strip-embedded --apply 'album:Example Album'
# Repair padding/free bloat on albums that already have a cover sidecar
sleeve strip-embedded --compact-padding --apply 'album:Example Album'

# Split a single-file rip into verified FLAC tracks
sleeve split "Inbox/Artist - Album [FLAC]" --originals /originals

# Keep running as a daemon with /healthz and POST /trigger
sleeve watch --tidy --listen 127.0.0.1:8080
```

## Docs

- [Commands & queries](docs/commands.md) — every subcommand, flag, query operator, and template field
- [Configuration](docs/configuration.md) — `config.yaml` reference, rate limits, `local` vs `nfs` storage, environment variables
- [Operations](docs/operations.md) — `watch` mode, Navidrome scan alignment, `tidy` settle/hooks/undo, and `split` verification
