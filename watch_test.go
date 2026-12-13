package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nizarcan/sleeve/internal/testlib"
)

func ageTree(t *testing.T, root string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	filepath.Walk(root, func(p string, _ os.FileInfo, err error) error {
		if err == nil {
			os.Chtimes(p, old, old)
		}
		return nil
	})
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func TestWatch(t *testing.T) {
	srv := fakeServices(t)
	root := t.TempDir()
	album := func(dir, name string) {
		testlib.Track(t, root, dir+"/01. song.flac", map[string]string{"ARTIST": "Artist", "ALBUM": name, "DATE": "2020", "TITLE": "Song", "TRACKNUMBER": "1"})
		os.WriteFile(filepath.Join(root, dir, "release.nfo"), []byte("nfo"), 0o644)
	}
	album("Inbox/Artist - One [FLAC]", "One")
	ageTree(t, root)
	album("Inbox/Artist - Two", "Two") // still being copied

	a := newApp(t, root)
	attachServices(a, srv)
	a.cfg.Tidy.Settle = time.Minute
	hookOut := filepath.Join(t.TempDir(), "hook.json")
	a.cfg.Tidy.Hook = "cat > '" + hookOut + "'"
	w := &watcher{a: a, tidy: true, interval: time.Minute}
	ctx := context.Background()

	w.pass(ctx)
	if !exists(filepath.Join(root, "Artist/One (2020)/01 - Song.flac")) || exists(filepath.Join(root, "Inbox/Artist - One [FLAC]")) {
		t.Fatal("settled album not tidied and leaned")
	}
	for _, f := range []string{"01. song.flac", "release.nfo"} {
		if !exists(filepath.Join(root, "Inbox/Artist - Two", f)) {
			t.Errorf("album being copied was touched: %s gone", f)
		}
	}
	if !w.pending {
		t.Error("held-back album not marked pending")
	}
	var ev struct {
		Event    string
		Root     string
		Releases []hookRelease
	}
	data, _ := os.ReadFile(hookOut)
	if err := json.Unmarshal(data, &ev); err != nil || ev.Event != "tidy" || ev.Root != root || len(ev.Releases) != 1 ||
		ev.Releases[0] != (hookRelease{"Inbox/Artist - One [FLAC]", "Artist/One (2020)", 1}) {
		t.Errorf("hook got %s (%v)", data, err)
	}

	ageTree(t, root)
	w.pass(ctx)
	if !exists(filepath.Join(root, "Artist/Two (2020)/01 - Song.flac")) || exists(filepath.Join(root, "Inbox")) || w.pending {
		t.Errorf("settled album not tidied on the next pass (pending=%v)", w.pending)
	}

	// Large drops go in batches of tidy.max_releases.
	a.cfg.Tidy.MaxReleases = 1
	album("Inbox/Three", "Three")
	album("Inbox/Four", "Four")
	ageTree(t, root)
	w.pass(ctx)
	if n := btoi(exists(filepath.Join(root, "Artist/Three (2020)"))) + btoi(exists(filepath.Join(root, "Artist/Four (2020)"))); n != 1 || !w.pending {
		t.Fatalf("first batch moved %d releases (pending=%v), want 1", n, w.pending)
	}
	w.pass(ctx)
	if !exists(filepath.Join(root, "Artist/Three (2020)")) || !exists(filepath.Join(root, "Artist/Four (2020)")) || w.pending {
		t.Error("second batch did not finish the drop")
	}

	items, _, _ := a.load()
	if len(items) != 4 {
		t.Errorf("index has %d items, want 4", len(items))
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
