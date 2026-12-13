package library

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	_ "modernc.org/sqlite"

	"github.com/nizarcan/sleeve/internal/config"
)

const schemaVersion = 1

const schema = `
CREATE TABLE IF NOT EXISTS items (
	id INTEGER PRIMARY KEY,
	path TEXT NOT NULL UNIQUE,
	mtime INTEGER NOT NULL,
	size INTEGER NOT NULL,
	scanned_at INTEGER NOT NULL,
	error TEXT NOT NULL DEFAULT '',
	format TEXT NOT NULL DEFAULT '',
	codec TEXT NOT NULL DEFAULT '',
	length_ms INTEGER NOT NULL DEFAULT 0,
	bitrate INTEGER NOT NULL DEFAULT 0,
	samplerate INTEGER NOT NULL DEFAULT 0,
	bitdepth INTEGER NOT NULL DEFAULT 0,
	channels INTEGER NOT NULL DEFAULT 0,
	images INTEGER NOT NULL DEFAULT 0,
	tags TEXT NOT NULL DEFAULT '{}',
	lyrics_status TEXT NOT NULL DEFAULT '',
	lyrics_checked INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS albums (
	dir TEXT NOT NULL,
	key TEXT NOT NULL,
	art_status TEXT NOT NULL DEFAULT '',
	art_source TEXT NOT NULL DEFAULT '',
	art_checked INTEGER NOT NULL DEFAULT 0,
	art_url TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (dir, key)
);
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
`

type DB struct{ db *sql.DB }

// FileStamp is the minimal metadata needed for incremental scan change checks.
type FileStamp struct {
	Mtime int64
	Size  int64
}

// Open creates or opens the library in local mode (WAL + synchronous=NORMAL).
func Open(file string) (*DB, error) {
	return OpenMode(file, config.DBModeLocal)
}

// OpenMode creates or opens the library. In "local" mode it uses WAL with
// synchronous=NORMAL for fast writes; in "nfs" mode it uses a rollback journal
// (DELETE) with synchronous=FULL because WAL is unsafe on network filesystems.
func OpenMode(file, mode string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", file)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)

	pragmas := `PRAGMA busy_timeout = 10000; PRAGMA journal_mode = WAL; PRAGMA synchronous = NORMAL;`
	if mode == config.DBModeNFS {
		pragmas = `PRAGMA busy_timeout = 10000; PRAGMA journal_mode = DELETE; PRAGMA synchronous = FULL;`
	}
	if _, err := db.Exec(pragmas); err != nil {
		db.Close()
		return nil, fmt.Errorf("init pragmas: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	var v int
	err = db.QueryRow(`SELECT value FROM meta WHERE key='schema'`).Scan(&v)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		db.Close()
		return nil, fmt.Errorf("read schema version: %w", err)
	}
	if v > schemaVersion {
		db.Close()
		return nil, fmt.Errorf("library schema %d is newer than this sleeve (%d)", v, schemaVersion)
	}
	if _, err := db.Exec(`INSERT OR REPLACE INTO meta VALUES ('schema', ?)`, schemaVersion); err != nil {
		db.Close()
		return nil, err
	}
	return &DB{db}, nil
}

func (d *DB) Close() error { return d.db.Close() }

const itemCols = `id, path, mtime, size, scanned_at, error, format, codec, length_ms, bitrate, samplerate, bitdepth, channels, images, tags, lyrics_status, lyrics_checked`

// ScanIndex returns only (path -> mtime, size) without decoding tag JSON.
func (d *DB) ScanIndex() (map[string]FileStamp, error) {
	rows, err := d.db.Query(`SELECT path, mtime, size FROM items`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]FileStamp{}
	for rows.Next() {
		var p string
		var st FileStamp
		if err := rows.Scan(&p, &st.Mtime, &st.Size); err != nil {
			return nil, err
		}
		out[p] = st
	}
	return out, rows.Err()
}

func (d *DB) Items() ([]*Item, error) {
	rows, err := d.db.Query(`SELECT ` + itemCols + ` FROM items ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Item
	for rows.Next() {
		it := &Item{}
		var lengthMS int64
		var tags string
		if err := rows.Scan(&it.ID, &it.Path, &it.Mtime, &it.Size, &it.ScannedAt, &it.Error, &it.Format, &it.Codec,
			&lengthMS, &it.Bitrate, &it.SampleRate, &it.BitDepth, &it.Channels, &it.Images, &tags,
			&it.LyricsStatus, &it.LyricsChecked); err != nil {
			return nil, err
		}
		it.Length = time.Duration(lengthMS) * time.Millisecond
		if err := json.Unmarshal([]byte(tags), &it.Tags); err != nil {
			return nil, fmt.Errorf("%s: tags: %w", it.Path, err)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

type Tx struct{ tx *sql.Tx }

func (d *DB) Begin() (*Tx, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return nil, err
	}
	return &Tx{tx}, nil
}

func (t *Tx) Commit() error   { return t.tx.Commit() }
func (t *Tx) Rollback() error { return t.tx.Rollback() }

// Upsert stores scan results; lyrics state survives unless the file changed.
func (t *Tx) Upsert(it *Item) error {
	tags, err := json.Marshal(it.Tags)
	if err != nil {
		return err
	}
	_, err = t.tx.Exec(`
INSERT INTO items (path, mtime, size, scanned_at, error, format, codec, length_ms, bitrate, samplerate, bitdepth, channels, images, tags)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(path) DO UPDATE SET
	mtime=excluded.mtime, size=excluded.size, scanned_at=excluded.scanned_at, error=excluded.error,
	format=excluded.format, codec=excluded.codec, length_ms=excluded.length_ms, bitrate=excluded.bitrate,
	samplerate=excluded.samplerate, bitdepth=excluded.bitdepth, channels=excluded.channels,
	images=excluded.images, tags=excluded.tags, lyrics_status='', lyrics_checked=0`,
		it.Path, it.Mtime, it.Size, it.ScannedAt, it.Error, it.Format, it.Codec, it.Length.Milliseconds(),
		it.Bitrate, it.SampleRate, it.BitDepth, it.Channels, it.Images, string(tags))
	return err
}

func (t *Tx) Delete(path string) error {
	_, err := t.tx.Exec(`DELETE FROM items WHERE path = ?`, path)
	return err
}

func (d *DB) AlbumStates() (map[[2]string]AlbumState, error) {
	rows, err := d.db.Query(`SELECT dir, key, art_status, art_source, art_checked, art_url FROM albums`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[[2]string]AlbumState{}
	for rows.Next() {
		var dir, key string
		var s AlbumState
		if err := rows.Scan(&dir, &key, &s.ArtStatus, &s.ArtSource, &s.ArtChecked, &s.ArtURL); err != nil {
			return nil, err
		}
		out[[2]string{dir, key}] = s
	}
	return out, rows.Err()
}

// PruneAlbumStates drops state for albums that no longer exist in a single transaction.
func (d *DB) PruneAlbumStates(albums []*Album) (int, error) {
	live := make(map[[2]string]bool, len(albums))
	for _, a := range albums {
		live[[2]string{a.Dir, a.Key}] = true
	}
	states, err := d.AlbumStates()
	if err != nil {
		return 0, err
	}
	var stale [][2]string
	for k := range states {
		if !live[k] {
			stale = append(stale, k)
		}
	}
	if len(stale) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	stmt, err := tx.Prepare(`DELETE FROM albums WHERE dir = ? AND key = ?`)
	if err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	for _, k := range stale {
		if _, err := stmt.Exec(k[0], k[1]); err != nil {
			stmt.Close()
			_ = tx.Rollback()
			return 0, err
		}
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(stale), nil
}

// AttachAlbumStates groups items into albums and attaches their stored art state.
func (d *DB) AttachAlbumStates(items []*Item, disc *regexp.Regexp) ([]*Album, error) {
	albums := Group(items, disc)
	states, err := d.AlbumStates()
	if err != nil {
		return nil, err
	}
	for _, a := range albums {
		a.State = states[[2]string{a.Dir, a.Key}]
	}
	return albums, nil
}

// Load returns all items and the albums derived from them, with stored state.
func (d *DB) Load(disc *regexp.Regexp) ([]*Item, []*Album, error) {
	items, err := d.Items()
	if err != nil {
		return nil, nil, err
	}
	albums, err := d.AttachAlbumStates(items, disc)
	if err != nil {
		return nil, nil, err
	}
	return items, albums, nil
}
