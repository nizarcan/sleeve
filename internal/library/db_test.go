package library

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/nizarcan/sleeve/internal/config"
)

func TestOpenModesAndSpecialPath(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{config.DBModeLocal, config.DBModeNFS} {
		t.Run(mode, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "lib #1?%20.db")
			db, err := OpenMode(p, mode)
			if err != nil {
				t.Fatalf("OpenMode(%s): %v", mode, err)
			}
			defer db.Close()

			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			if err := tx.Upsert(&Item{Path: "A/01.flac", Mtime: 100, Size: 200, Tags: map[string][]string{"TITLE": {"Song"}}}); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}

			idx, err := db.ScanIndex()
			if err != nil {
				t.Fatal(err)
			}
			if got := idx["A/01.flac"]; got != (FileStamp{Mtime: 100, Size: 200}) {
				t.Fatalf("ScanIndex = %+v", got)
			}
		})
	}
}

func TestPruneAlbumStatesBatched(t *testing.T) {
	t.Parallel()
	db, err := Open(filepath.Join(t.TempDir(), "sleeve.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	w := db.Writer()
	w.SetAlbumState("A/One", "k1", AlbumState{ArtStatus: "found"})
	w.SetAlbumState("B/Two", "k2", AlbumState{ArtStatus: "found"})
	w.SetAlbumState("C/Three", "k3", AlbumState{ArtStatus: "notfound"})
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}

	n, err := db.PruneAlbumStates([]*Album{{Dir: "A/One", Key: "k1"}})
	if err != nil || n != 2 {
		t.Fatalf("PruneAlbumStates = %d, %v; want 2", n, err)
	}
	states, err := db.AlbumStates()
	if err != nil || len(states) != 1 || states[[2]string{"A/One", "k1"}].ArtStatus != "found" {
		t.Fatalf("remaining states = %+v, %v", states, err)
	}
}

func TestWriterClearsPoisonedBatchOnMidTxError(t *testing.T) {
	t.Parallel()
	db, err := Open(filepath.Join(t.TempDir(), "sleeve.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	tx, _ := db.Begin()
	tx.Upsert(&Item{Path: "a.flac", Tags: map[string][]string{}})
	tx.Upsert(&Item{Path: "b.flac", Tags: map[string][]string{}})
	tx.Commit()

	w := db.Writer()
	// First op is valid, second violates UNIQUE(path) constraint.
	_ = w.add(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE items SET lyrics_status = 'synced' WHERE path = 'a.flac'`)
		return err
	})
	_ = w.RenameItem("a.flac", "b.flac")
	if err := w.Flush(); err == nil {
		t.Fatal("expected constraint error")
	}

	// Subsequent writes must not be wedged by the failed batch.
	if err := w.SetLyrics(1, "plain", time.Now()); err != nil {
		t.Fatalf("SetLyrics after failed batch: %v", err)
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush after failed batch: %v", err)
	}
}
