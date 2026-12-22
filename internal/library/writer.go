package library

import (
	"database/sql"
	"sync"
	"time"
)

// Writer batches state updates into transactions. The library usually sits
// on NFS, where every synchronous commit costs tens of milliseconds.
// Safe for concurrent use; batches flush at 500 updates or every 10s.
type Writer struct {
	db      *DB
	mu      sync.Mutex
	pending []func(*sql.Tx) error
	last    time.Time
}

func (d *DB) Writer() *Writer { return &Writer{db: d, last: time.Now()} }

func (w *Writer) SetLyrics(id int64, status string, at time.Time) error {
	return w.add(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE items SET lyrics_status = ?, lyrics_checked = ? WHERE id = ?`, status, at.Unix(), id)
		return err
	})
}

func (w *Writer) SetAlbumState(dir, key string, s AlbumState) error {
	return w.add(func(tx *sql.Tx) error {
		_, err := tx.Exec(`
INSERT INTO albums (dir, key, art_status, art_source, art_checked, art_url) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(dir, key) DO UPDATE SET art_status=excluded.art_status, art_source=excluded.art_source,
	art_checked=excluded.art_checked, art_url=excluded.art_url`,
			dir, key, s.ArtStatus, s.ArtSource, s.ArtChecked, s.ArtURL)
		return err
	})
}

// RenameItem follows a file move so its state survives.
func (w *Writer) RenameItem(from, to string) error {
	return w.add(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE items SET path = ? WHERE path = ?`, to, from)
		return err
	})
}

// SetItemFileState updates cached file stats after a metadata-only rewrite
// that preserves tags (such as strip-embedded), so the next scan treats the
// file as unchanged instead of re-reading it.
func (w *Writer) SetItemFileState(path string, mtime, size int64, images int) error {
	return w.add(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE items SET mtime = ?, size = ?, images = ?, scanned_at = ? WHERE path = ?`,
			mtime, size, images, time.Now().Unix(), path)
		return err
	})
}

// RenameAlbumDir moves art state along with an album folder.
func (w *Writer) RenameAlbumDir(from, to string) error {
	return w.add(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE OR IGNORE albums SET dir = ? WHERE dir = ?`, to, from)
		return err
	})
}

func (w *Writer) add(fn func(*sql.Tx) error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pending = append(w.pending, fn)
	if len(w.pending) >= 500 || time.Since(w.last) >= 10*time.Second {
		return w.flush()
	}
	return nil
}

func (w *Writer) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.flush()
}

func (w *Writer) flush() error {
	w.last = time.Now()
	if len(w.pending) == 0 {
		return nil
	}
	tx, err := w.db.db.Begin()
	if err != nil {
		return err
	}
	for _, fn := range w.pending {
		if err := fn(tx); err != nil {
			_ = tx.Rollback()
			clear(w.pending)
			w.pending = w.pending[:0]
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	clear(w.pending)
	w.pending = w.pending[:0]
	return nil
}
