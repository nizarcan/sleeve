package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nizarcan/sleeve/internal/navidrome"
	"github.com/nizarcan/sleeve/internal/testlib"
)

// fakeNavidrome scans in one status poll and records, at each scan start,
// whether probe exists.
type fakeNavidrome struct {
	mu       sync.Mutex
	scans    int
	scanning bool
	seen     []bool
	probe    string
}

func (f *fakeNavidrome) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Query().Get("t") == "" || r.URL.Query().Get("u") != "admin" {
		json.NewEncoder(w).Encode(map[string]any{"subsonic-response": map[string]any{"status": "failed", "error": map[string]any{"message": "auth"}}})
		return
	}
	switch r.URL.Path {
	case "/rest/startScan":
		f.scanning = true
		_, err := os.Stat(f.probe)
		f.seen = append(f.seen, err == nil)
	case "/rest/getScanStatus":
		if f.scanning {
			f.scanning = false
			f.scans++
			json.NewEncoder(w).Encode(map[string]any{"subsonic-response": map[string]any{"status": "ok",
				"scanStatus": map[string]any{"scanning": true, "count": 1, "lastScan": "old"}}})
			return
		}
	}
	json.NewEncoder(w).Encode(map[string]any{"subsonic-response": map[string]any{"status": "ok",
		"scanStatus": map[string]any{"scanning": false, "count": 1, "lastScan": fmt.Sprintf("scan-%d", f.scans)}}})
}

func TestTidyFlow(t *testing.T) {
	fakeSrv := fakeServices(t)
	root := t.TempDir()
	src := testlib.Track(t, root, "Downloads/Artist - Record [FLAC]/01. one.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Record", "TITLE": "One", "TRACKNUMBER": "1", "DATE": "2021"})
	os.WriteFile(filepath.Join(root, "Downloads/Artist - Record [FLAC]/01. one.lrc"), []byte("[00:01.00] x"), 0o644)
	os.WriteFile(filepath.Join(root, "Downloads/Artist - Record [FLAC]/Front.png"), img(t, 400, 400, true), 0o644)
	os.WriteFile(filepath.Join(root, "Downloads/Artist - Record [FLAC]/release.nfo"), []byte("nfo"), 0o644)

	fake := &fakeNavidrome{probe: src}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	a := newApp(t, root)
	attachServices(a, fakeSrv)
	a.cfg.Navidrome.URL, a.cfg.Navidrome.User, a.cfg.Navidrome.Password = srv.URL, "admin", "pw"
	ctx := context.Background()
	if err := cmdRun(ctx, a, nil); err != nil {
		t.Fatal(err)
	}

	// Dry run changes nothing.
	if err := cmdTidy(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatal("dry run moved files")
	}

	a.navidromePoll = time.Millisecond
	if err := cmdTidy(ctx, a, []string{"--apply"}); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(root, "Artist/Record (2021)")
	for _, f := range []string{"01 - One.flac", "01 - One.lrc", "cover.png"} {
		if _, err := os.Stat(filepath.Join(dest, f)); err != nil {
			t.Errorf("%s missing after tidy", f)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "Downloads")); !os.IsNotExist(err) {
		t.Error("source folder (with .nfo) not leaned and pruned")
	}
	if fmt.Sprint(fake.seen) != "[true false]" {
		t.Errorf("scans saw the source file as %v, want [true false] (scan, move, scan)", fake.seen)
	}

	// The index followed the move: same row, lyrics state kept, nothing to re-fetch.
	items, _, _ := a.load()
	if len(items) != 1 || items[0].Path != "Artist/Record (2021)/01 - One.flac" || items[0].LyricsStatus != "present" {
		t.Fatalf("index after tidy: %+v", items[0])
	}
	a.http = newApp(t, root).http
	if err := cmdRun(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	if c := a.http.Counts(); c != "" {
		t.Errorf("run after tidy made requests: %s", c)
	}

	logs, _ := filepath.Glob(filepath.Join(filepath.Dir(a.cfg.Library), "tidy", "undo-*.jsonl"))
	if len(logs) != 1 {
		t.Fatalf("undo logs: %v", logs)
	}
	if err := cmdTidy(ctx, a, []string{"--undo", logs[0]}); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{src, filepath.Join(filepath.Dir(src), "01. one.lrc"), filepath.Join(filepath.Dir(src), "Front.png")} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("undo did not restore %s", filepath.Base(f))
		}
	}
	items, _, _ = a.load()
	if items[0].Path != "Downloads/Artist - Record [FLAC]/01. one.flac" {
		t.Errorf("index after undo: %s", items[0].Path)
	}
}

func TestNavidromeAuthError(t *testing.T) {
	srv := httptest.NewServer(&fakeNavidrome{})
	defer srv.Close()
	if _, err := navidrome.New(srv.URL, "nobody", "pw").Status(context.Background()); err == nil {
		t.Error("auth failure not reported")
	}
}

func TestTidyLeavesUnsplitCueRipInPlace(t *testing.T) {
	fakeSrv := fakeServices(t)
	root := t.TempDir()
	ripAudio := testlib.Track(t, root, "Athena - Holigan/Athena - Holigan.flac",
		map[string]string{"ARTIST": "Marilyn Manson", "ALBUM": "The Beautiful People", "TITLE": "Holigan", "DATE": "1997"})
	ripCue := filepath.Join(root, "Athena - Holigan/Athena - Holigan.cue")
	cueBody := "PERFORMER \"Athena\"\nTITLE \"Holigan\"\nFILE \"Athena - Holigan.flac\" WAVE\n  TRACK 01 AUDIO\n    TITLE \"One\"\n    INDEX 01 00:00:00\n  TRACK 02 AUDIO\n    TITLE \"Two\"\n    INDEX 01 00:01:00\n"
	if err := os.WriteFile(ripCue, []byte(cueBody), 0o644); err != nil {
		t.Fatal(err)
	}

	a := newApp(t, root)
	attachServices(a, fakeSrv)
	ctx := context.Background()
	if err := cmdTidy(ctx, a, []string{"--apply"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{ripAudio, ripCue} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("unsplit rip file %s was moved or deleted: %v", filepath.Base(p), err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "Marilyn Manson")); !os.IsNotExist(err) {
		t.Error("tidy moved unsplit cue rip into target folder")
	}
}
