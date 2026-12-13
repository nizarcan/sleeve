package lyrics

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nizarcan/sleeve/internal/config"
	"github.com/nizarcan/sleeve/internal/httpx"
	"github.com/nizarcan/sleeve/internal/library"
)

func newTestFetcher(t *testing.T, root, baseURL string) (*Fetcher, *library.DB) {
	t.Helper()
	cfg := config.Default()
	cfg.Directory = root
	cfg.Library = filepath.Join(t.TempDir(), "sleeve.db")
	cfg.HTTP.Retries = 0
	cfg.HTTP.Providers = nil
	db, err := library.Open(cfg.Library)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := New(cfg, httpx.New(cfg.HTTP, "test"), db)
	f.BaseURL = baseURL
	return f, db
}

func TestForbiddenIsErrorNotNotFound(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "blocked", http.StatusForbidden)
	}))
	defer srv.Close()

	root := t.TempDir()
	f, _ := newTestFetcher(t, root, srv.URL)
	it := &library.Item{
		ID: 1, Path: "a.flac", Length: 180 * time.Second,
		Tags: map[string][]string{"ARTIST": {"Artist"}, "TITLE": {"Song"}, "ALBUM": {"Album"}},
	}
	res := f.Run(context.Background(), []*library.Item{it}, Options{}, 1)
	if res.Errors != 1 || res.NotFound != 0 {
		t.Fatalf("403 returned %s, want errors=1 notfound=0", res.String())
	}
}

func TestSearchRankingPrefersSyncedAndAlbumMatch(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/get" {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode([]map[string]any{
			{"trackName": "Song", "artistName": "Artist", "albumName": "Wrong Album", "duration": 182.0, "syncedLyrics": "[00:01.00] wrong"},
			{"trackName": "Song", "artistName": "Artist", "albumName": "Right Album", "duration": 180.0, "syncedLyrics": "[00:01.00] right"},
			{"trackName": "Song", "artistName": "Artist", "albumName": "Right Album", "duration": 180.0, "plainLyrics": "plain"},
		})
	}))
	defer srv.Close()

	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "a.flac"), []byte("x"), 0o644)
	f, _ := newTestFetcher(t, root, srv.URL)
	it := &library.Item{
		ID: 1, Path: "a.flac", Length: 180 * time.Second,
		Tags: map[string][]string{"ARTIST": {"Artist"}, "TITLE": {"Song"}, "ALBUM": {"Right Album"}},
	}
	res := f.Run(context.Background(), []*library.Item{it}, Options{}, 1)
	if res.Synced != 1 {
		t.Fatalf("got %s", res.String())
	}
	got, err := os.ReadFile(filepath.Join(root, "a.lrc"))
	if err != nil || string(got) != "[00:01.00] right" {
		t.Fatalf("lrc = %q, %v", got, err)
	}
}

func TestRecheckUpgradesPlainToSynced(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"syncedLyrics": "[00:05.00] now synced",
			"plainLyrics":  "old plain",
		})
	}))
	defer srv.Close()

	root := t.TempDir()
	lrcPath := filepath.Join(root, "01.lrc")
	os.WriteFile(lrcPath, []byte("old plain"), 0o644)

	f, db := newTestFetcher(t, root, srv.URL)
	tx, _ := db.Begin()
	tx.Upsert(&library.Item{Path: "01.flac", Length: 120 * time.Second, Tags: map[string][]string{"ARTIST": {"A"}, "TITLE": {"T"}}})
	tx.Commit()
	items, _ := db.Items()
	items[0].LyricsStatus = StatusPlain

	// Without --recheck: stays present.
	res := f.Run(context.Background(), items, Options{Recheck: false}, 1)
	if res.Present != 1 {
		t.Fatalf("without recheck: %s", res.String())
	}

	// With --recheck: upgrades plain .lrc to synced .lrc.
	res = f.Run(context.Background(), items, Options{Recheck: true}, 1)
	if res.Synced != 1 {
		t.Fatalf("with recheck: %s", res.String())
	}
	got, _ := os.ReadFile(lrcPath)
	if string(got) != "[00:05.00] now synced" {
		t.Fatalf("upgraded lrc = %q", got)
	}
}

func TestFirstArtistFallback(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/get" && r.URL.Query().Get("artist_name") == "Kendrick Lamar" {
			json.NewEncoder(w).Encode(map[string]any{"syncedLyrics": "[00:01.00] ok"})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	root := t.TempDir()
	f, _ := newTestFetcher(t, root, srv.URL)
	it := &library.Item{
		ID: 1, Path: "k.flac", Length: 200 * time.Second,
		Tags: map[string][]string{"ARTIST": {"Kendrick Lamar feat. SZA"}, "TITLE": {"All The Stars"}},
	}
	res := f.Run(context.Background(), []*library.Item{it}, Options{}, 1)
	if res.Synced != 1 {
		t.Fatalf("FirstArtist fallback failed: %s", res.String())
	}
}
