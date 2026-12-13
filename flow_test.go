package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/nizarcan/sleeve/internal/art"
	"github.com/nizarcan/sleeve/internal/config"
	"github.com/nizarcan/sleeve/internal/httpx"
	"github.com/nizarcan/sleeve/internal/library"
	"github.com/nizarcan/sleeve/internal/lyrics"
	"github.com/nizarcan/sleeve/internal/testlib"
)

func img(t *testing.T, w, h int, asPNG bool) []byte {
	t.Helper()
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range m.Pix {
		m.Pix[i] = 200
	}
	m.Set(0, 0, color.Black)
	var buf bytes.Buffer
	var err error
	if asPNG {
		err = png.Encode(&buf, m)
	} else {
		err = jpeg.Encode(&buf, m, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func fakeServices(t *testing.T) *httptest.Server {
	big := img(t, 1500, 1500, false)
	mux := http.NewServeMux()
	writeJSON := func(w http.ResponseWriter, v any) { json.NewEncoder(w).Encode(v) }
	mux.HandleFunc("/mb/release-group", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"release-groups": []any{}})
	})
	mux.HandleFunc("/deezer/search/album", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Query().Get("q"), "Album Two") {
			writeJSON(w, map[string]any{"data": []any{}})
			return
		}
		writeJSON(w, map[string]any{"data": []any{
			map[string]any{"title": "Something Else", "cover_xl": "http://" + r.Host + "/img/wrong.jpg", "artist": map[string]string{"name": "Artist B"}},
			map[string]any{"title": "Album Two (Deluxe)", "cover_xl": "http://" + r.Host + "/img/two.jpg", "artist": map[string]string{"name": "Artist B"}},
		}})
	})
	mux.HandleFunc("/img/two.jpg", func(w http.ResponseWriter, r *http.Request) { w.Write(big) })
	mux.HandleFunc("/lrclib/get", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("track_name") {
		case "Synced":
			writeJSON(w, map[string]any{"syncedLyrics": "[00:01.00] la", "plainLyrics": "la"})
		case "Plain":
			writeJSON(w, map[string]any{"syncedLyrics": nil, "plainLyrics": "just words"})
		case "Instr":
			writeJSON(w, map[string]any{"instrumental": true})
		case "Too Long":
			http.Error(w, "bad duration", http.StatusBadRequest)
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("/lrclib/search", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("track_name") != "Searchable" {
			writeJSON(w, []any{})
			return
		}
		writeJSON(w, []any{
			map[string]any{"trackName": "Searchable", "artistName": "Artist C", "duration": 200, "syncedLyrics": "[00:01.00] wrong"},
			map[string]any{"trackName": "Searchable", "artistName": "Artist C", "duration": 3, "syncedLyrics": "[00:01.00] right"},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	lyrics.BaseURL = srv.URL + "/lrclib"
	return srv
}

func newApp(t *testing.T, root string) *app {
	t.Helper()
	cfg := config.Default()
	cfg.Directory = root
	cfg.Library = filepath.Join(t.TempDir(), "sleeve.db")
	cfg.Workers = 2
	cfg.Art.Sources = []string{"filesystem", "musicbrainz", "deezer"}
	cfg.HTTP.Retries = 0
	cfg.HTTP.Providers = nil
	cfg.Tidy.Settle = 0
	db, err := library.Open(cfg.Library)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &app{cfg: cfg, db: db, disc: regexp.MustCompile(cfg.Scan.DiscFolder), http: httpx.New(cfg.HTTP, "test")}
}

func attachServices(a *app, srv *httptest.Server) {
	a.artEndpoints = art.Endpoints{
		CAA:         srv.URL + "/caa",
		MusicBrainz: srv.URL + "/mb",
		Deezer:      srv.URL + "/deezer",
		ITunes:      srv.URL + "/itunes",
		Fanart:      srv.URL + "/fanart",
		LastFM:      srv.URL + "/lastfm",
	}
}
func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestFlow(t *testing.T) {
	srv := fakeServices(t)
	root := t.TempDir()
	tr := func(rel string, tags map[string]string) string { return testlib.Track(t, root, rel, tags) }
	a1 := tr("Artist A/Album One (2020)/01 Synced.flac", map[string]string{"ARTIST": "Artist A", "ALBUM": "Album One", "TITLE": "Synced", "TRACKNUMBER": "1/3", "DATE": "2020"})
	tr("Artist A/Album One (2020)/03 Instr.flac", map[string]string{"ARTIST": "Artist A", "ALBUM": "Album One", "TITLE": "Instr", "TRACKNUMBER": "3/3"})
	os.MkdirAll(filepath.Join(root, "Artist A/Album One (2020)/Scans"), 0o755)
	os.WriteFile(filepath.Join(root, "Artist A/Album One (2020)/Scans/Back.png"), img(t, 400, 400, true), 0o644)
	os.WriteFile(filepath.Join(root, "Artist A/Album One (2020)/Scans/Front.png"), img(t, 400, 400, true), 0o644)
	os.WriteFile(filepath.Join(root, "Artist A/Album One (2020)/proof.jpg"), img(t, 400, 400, false), 0o644)
	tr("Artist B/Album Two/CD1/01.mp3", map[string]string{"ARTIST": "Artist B", "ALBUM": "Album Two", "TITLE": "Plain", "DISCNUMBER": "1"})
	tr("Artist B/Album Two/CD2/01.mp3", map[string]string{"ARTIST": "Artist B", "ALBUM": "Album Two", "TITLE": "Nothing", "DISCNUMBER": "2"})
	tr("Artist C/Album Three/01.mp3", map[string]string{"ARTIST": "Artist C", "ALBUM": "Album Three", "TITLE": "Searchable"})
	os.WriteFile(filepath.Join(root, "Artist C/Album Three/cover.jpg"), []byte("existing"), 0o644)
	os.WriteFile(filepath.Join(root, "Artist C/Album Three/01.lrc"), []byte("mine"), 0o644)
	tr("Artist C/Album Four/01.mp3", map[string]string{"ARTIST": "Artist C", "ALBUM": "Album Four", "TITLE": "Searchable"})
	tr("Loose/x.mp3", map[string]string{"TITLE": "Synced", "ARTIST": "Someone"})
	tr("Loose/mix.mp3", map[string]string{"TITLE": "Too Long", "ARTIST": "Someone"})
	os.WriteFile(filepath.Join(root, "Loose/broken.flac"), []byte("not audio"), 0o644)
	os.MkdirAll(filepath.Join(root, ".hidden"), 0o755)
	os.WriteFile(filepath.Join(root, ".hidden/h.mp3"), []byte("x"), 0o644)

	a := newApp(t, root)
	attachServices(a, srv)
	ctx := context.Background()
	if err := cmdRun(ctx, a, nil); err != nil {
		t.Fatal(err)
	}

	items, albums, _ := a.load()
	if len(items) != 9 {
		t.Fatalf("items = %d, want 9 (hidden skipped, broken kept as error)", len(items))
	}
	status := map[string]string{}
	for _, al := range albums {
		status[al.Dir] = al.State.ArtStatus + "/" + al.State.ArtSource
	}
	want := map[string]string{
		"Artist A/Album One (2020)": "found/filesystem",
		"Artist B/Album Two":        "found/deezer",
		"Artist C/Album Three":      "present/",
		"Artist C/Album Four":       "notfound/",
		"Loose":                     "untagged/",
	}
	for dir, w := range want {
		if status[dir] != w {
			t.Errorf("art %s = %q, want %q", dir, status[dir], w)
		}
	}
	cover := filepath.Join(root, "Artist B/Album Two/cover.jpg")
	if c, _, err := image.DecodeConfig(strings.NewReader(read(t, cover))); err != nil || c.Width != 1200 {
		t.Errorf("deezer cover: %v width=%d", err, c.Width)
	}
	if c, f, err := image.DecodeConfig(strings.NewReader(read(t, filepath.Join(root, "Artist A/Album One (2020)/cover.jpg")))); err != nil || c.Width != 400 || f != "jpeg" {
		t.Errorf("filesystem cover: %v %s width=%d", err, f, c.Width)
	}
	if got := read(t, filepath.Join(root, "Artist C/Album Three/cover.jpg")); got != "existing" {
		t.Error("existing cover overwritten")
	}

	lrc := map[string]string{
		"Artist A/Album One (2020)/01 Synced.lrc": "[00:01.00] la",
		"Artist B/Album Two/CD1/01.lrc":           "just words",
		"Artist C/Album Three/01.lrc":             "mine",
		"Artist C/Album Four/01.lrc":              "[00:01.00] right",
		"Loose/x.lrc":                             "[00:01.00] la",
	}
	for p, w := range lrc {
		if got := read(t, filepath.Join(root, p)); got != w {
			t.Errorf("%s = %q, want %q", p, got, w)
		}
	}
	for _, it := range items {
		if strings.HasSuffix(it.Path, "03 Instr.flac") && it.LyricsStatus != lyrics.StatusInstrumental {
			t.Errorf("instrumental status = %q", it.LyricsStatus)
		}
		if strings.HasSuffix(it.Path, "mix.mp3") && it.LyricsStatus != lyrics.StatusNotFound {
			t.Errorf("rejected lookup status = %q, want notfound", it.LyricsStatus)
		}
		if strings.HasSuffix(it.Path, "broken.flac") && it.Error == "" {
			t.Error("broken file has no error")
		}
	}

	// Second run: nothing re-read, misses cached, no requests.
	a.http = httpx.New(a.cfg.HTTP, "test")
	if err := cmdRun(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	if c := a.http.Counts(); c != "" {
		t.Errorf("second run made requests: %s", c)
	}
	items, albums, _ = a.load()
	for _, it := range items {
		if strings.HasSuffix(it.Path, "01 Synced.flac") && it.LyricsStatus != lyrics.StatusSynced {
			t.Errorf("second run rewrote lyrics status to %q", it.LyricsStatus)
		}
	}
	for _, al := range albums {
		if al.Dir == "Artist B/Album Two" && (al.State.ArtStatus != art.StatusFound || al.State.ArtSource != "deezer") {
			t.Errorf("second run rewrote art state to %+v", al.State)
		}
	}

	// Vanished files are pruned; changed files re-read.
	os.Remove(a1)
	tr("Artist C/Album Four/01.mp3", map[string]string{"ARTIST": "Artist C", "ALBUM": "Album Four", "TITLE": "Renamed"})
	if err := cmdScan(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	items, _, _ = a.load()
	if len(items) != 8 {
		t.Errorf("after delete: %d items", len(items))
	}
	for _, it := range items {
		if it.Path == "Artist C/Album Four/01.mp3" && (it.Title() != "Renamed" || it.LyricsStatus != "") {
			t.Errorf("changed file not refreshed: %q %q", it.Title(), it.LyricsStatus)
		}
	}

	// Refuse to prune when the library looks unmounted.
	for _, d := range []string{"Artist A", "Artist B", "Artist C", "Loose"} {
		os.RemoveAll(filepath.Join(root, d))
	}
	if err := cmdScan(ctx, a, nil); err == nil {
		t.Error("empty library pruned everything")
	}
}
