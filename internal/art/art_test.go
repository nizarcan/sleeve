package art

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nizarcan/sleeve/internal/config"
	"github.com/nizarcan/sleeve/internal/httpx"
	"github.com/nizarcan/sleeve/internal/library"
)

func makeJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range m.Pix {
		m.Pix[i] = 180
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, m, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makePNG(t *testing.T, w, h int, alpha uint8) []byte {
	t.Helper()
	m := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			m.SetNRGBA(x, y, color.NRGBA{R: 100, G: 150, B: 200, A: alpha})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, m); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestPrepare(t *testing.T) {
	t.Parallel()

	// Valid JPEG within bounds passes through untouched.
	jpg := makeJPEG(t, 500, 500)
	out, w, err := Prepare(jpg, 1200, 300, 90)
	if err != nil || w != 500 || !bytes.Equal(out, jpg) {
		t.Fatalf("passthrough failed: w=%d err=%v same=%v", w, err, bytes.Equal(out, jpg))
	}

	// Corrupt/truncated JPEG is rejected even though its header is valid.
	truncated := jpg[:len(jpg)/2]
	if _, _, err := Prepare(truncated, 1200, 300, 90); !errors.Is(err, ErrInvalidImage) {
		t.Fatalf("truncated JPEG accepted: %v", err)
	}

	// Oversized portrait image scales longest edge to maxWidth.
	tall := makeJPEG(t, 1000, 1800)
	out, _, err = Prepare(tall, 900, 300, 90)
	if err != nil {
		t.Fatalf("tall resize: %v", err)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(out))
	if err != nil || cfg.Height != 900 || cfg.Width != 500 {
		t.Fatalf("tall resized dims = %dx%d (%v), want 500x900", cfg.Width, cfg.Height, err)
	}

	// Transparent PNG composites onto white.
	trPNG := makePNG(t, 400, 400, 0)
	out, w, err = Prepare(trPNG, 1200, 300, 90)
	if err != nil || w != 400 {
		t.Fatalf("transparent PNG: w=%d err=%v", w, err)
	}
	img, _, err := image.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	r, g, b, _ := img.At(0, 0).RGBA()
	if r>>8 < 250 || g>>8 < 250 || b>>8 < 250 {
		t.Errorf("transparent pixel not white: %d,%d,%d", r>>8, g>>8, b>>8)
	}

	// Too small & bad aspect ratio rejected.
	if _, _, err := Prepare(makeJPEG(t, 100, 100), 1200, 300, 90); !errors.Is(err, ErrInvalidImage) {
		t.Errorf("small image accepted: %v", err)
	}
	if _, _, err := Prepare(makeJPEG(t, 1000, 300), 1200, 100, 90); !errors.Is(err, ErrInvalidImage) {
		t.Errorf("banner image accepted: %v", err)
	}
}

func newTestFetcher(t *testing.T, root string, sources []string, ep Endpoints) (*Fetcher, *library.DB) {
	t.Helper()
	cfg := config.Default()
	cfg.Directory = root
	cfg.Library = filepath.Join(t.TempDir(), "sleeve.db")
	cfg.Art.Sources = sources
	cfg.Art.FanartKey = "fanart-key"
	cfg.Art.LastFMKey = "lastfm-key"
	cfg.HTTP.Retries = 0
	cfg.HTTP.Providers = nil
	db, err := library.Open(cfg.Library)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f, err := New(cfg, httpx.New(cfg.HTTP, "test"), db)
	if err != nil {
		t.Fatal(err)
	}
	f.Endpoints = ep
	return f, db
}

func TestDownloadOutageMarkedErrorNotNotFound(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "Artist/Album"), 0o755)
	f, db := newTestFetcher(t, root, []string{"coverartarchive"}, Endpoints{CAA: srv.URL})

	al := &library.Album{
		Dir: "Artist/Album", Key: "artist\x00album", AlbumArtist: "Artist", Name: "Album",
		Items: []*library.Item{{Tags: map[string][]string{"MUSICBRAINZ_ALBUMID": {"mbid-1"}}}},
	}
	res := f.Run(context.Background(), []*library.Album{al}, Options{}, 1)
	if res.Errors != 1 || res.NotFound != 0 {
		t.Fatalf("CAA 503 outage got %s; want errors=1 notfound=0", res.String())
	}
	states, _ := db.AlbumStates()
	if st := states[[2]string{al.Dir, al.Key}]; st.ArtStatus != StatusError {
		t.Fatalf("stored status = %q, want %q", st.ArtStatus, StatusError)
	}
}

func TestDeezerAndLastFMQuotaErrors(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/deezer"):
			json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"type": "OAuthException", "code": 4, "message": "Quota limit exceeded"},
			})
		case strings.HasPrefix(r.URL.Path, "/lastfm"):
			json.NewEncoder(w).Encode(map[string]any{"error": 29, "message": "Rate limit exceeded"})
		}
	}))
	defer srv.Close()

	for _, src := range []string{"deezer", "lastfm"} {
		t.Run(src, func(t *testing.T) {
			root := t.TempDir()
			os.MkdirAll(filepath.Join(root, "A/B"), 0o755)
			f, _ := newTestFetcher(t, root, []string{src}, Endpoints{Deezer: srv.URL + "/deezer", LastFM: srv.URL + "/lastfm"})
			al := &library.Album{Dir: "A/B", Key: "a\x00b", AlbumArtist: "Artist", Name: "Album"}
			res := f.Run(context.Background(), []*library.Album{al}, Options{}, 1)
			if res.Errors != 1 || res.NotFound != 0 {
				t.Fatalf("%s quota error returned %s, want errors=1", src, res.String())
			}
		})
	}
}

func TestFanartSortsByLikesAndLastFMError6IsNotFound(t *testing.T) {
	t.Parallel()
	lowImg := makeJPEG(t, 400, 400)
	highImg := makeJPEG(t, 600, 600)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fanart/music/albums/rg-1":
			json.NewEncoder(w).Encode(map[string]any{
				"albums": map[string]any{
					"rg-1": map[string]any{
						"albumcover": []map[string]string{
							{"url": "http://" + r.Host + "/img/low.jpg", "likes": "2"},
							{"url": "http://" + r.Host + "/img/high.jpg", "likes": "15"},
						},
					},
				},
			})
		case "/img/low.jpg":
			w.Write(lowImg)
		case "/img/high.jpg":
			w.Write(highImg)
		case "/lastfm/":
			json.NewEncoder(w).Encode(map[string]any{"error": 6, "message": "Album not found"})
		}
	}))
	defer srv.Close()

	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "A/Liked"), 0o755)
	os.MkdirAll(filepath.Join(root, "A/Missing"), 0o755)

	ep := Endpoints{Fanart: srv.URL + "/fanart", LastFM: srv.URL + "/lastfm"}
	f, _ := newTestFetcher(t, root, []string{"fanarttv", "lastfm"}, ep)

	al1 := &library.Album{
		Dir: "A/Liked", Key: "a\x00liked", AlbumArtist: "A", Name: "Liked",
		Items: []*library.Item{{Tags: map[string][]string{"MUSICBRAINZ_RELEASEGROUPID": {"rg-1"}}}},
	}
	al2 := &library.Album{Dir: "A/Missing", Key: "a\x00missing", AlbumArtist: "A", Name: "Missing"}
	res := f.Run(context.Background(), []*library.Album{al1, al2}, Options{}, 2)
	if res.Found != 1 || res.NotFound != 1 || res.Errors != 0 {
		t.Fatalf("got %s", res.String())
	}
	got, err := os.ReadFile(filepath.Join(root, "A/Liked/cover.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, _, _ := image.DecodeConfig(bytes.NewReader(got))
	if cfg.Width != 600 {
		t.Fatalf("expected highest-liked 600px cover, got %dpx", cfg.Width)
	}
}

func TestITunesAndURLOverride(t *testing.T) {
	t.Parallel()
	cover := makeJPEG(t, 500, 500)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/itunes/search":
			json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"artistName": "Café", "collectionName": "Night", "artworkUrl100": "http://" + r.Host + "/img/100x100bb.jpg"},
				},
			})
		case "/img/1200x1200bb.jpg", "/manual.jpg":
			w.Write(cover)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "Cafe/Night"), 0o755)
	os.MkdirAll(filepath.Join(root, "Emb/Album"), 0o755)
	f, _ := newTestFetcher(t, root, []string{"itunes"}, Endpoints{ITunes: srv.URL + "/itunes"})

	// Mojibake artist tag is repaired before querying iTunes.
	al1 := &library.Album{Dir: "Cafe/Night", Key: "cafe\x00night", AlbumArtist: "CafÃ©", Name: "Night"}
	res := f.Run(context.Background(), []*library.Album{al1}, Options{}, 1)
	if res.Found != 1 {
		t.Fatalf("itunes mojibake lookup got %s", res.String())
	}

	// Explicit --url overrides SkipEmbedded so user can still write a sidecar.
	al2 := &library.Album{
		Dir: "Emb/Album", Key: "emb\x00album", AlbumArtist: "Emb", Name: "Album",
		Items: []*library.Item{{Images: 1}},
	}
	res = f.Run(context.Background(), []*library.Album{al2}, Options{URL: srv.URL + "/manual.jpg"}, 1)
	if res.Found != 1 {
		t.Fatalf("explicit --url skipped embedded album: %s", res.String())
	}
}
