package library

import (
	"regexp"
	"testing"
)

func item(path, artist, album string) *Item {
	return &Item{Path: path, Tags: map[string][]string{"ALBUMARTIST": {artist}, "ALBUM": {album}, "TRACKNUMBER": {"2/9"}}}
}

func TestGroup(t *testing.T) {
	disc := regexp.MustCompile(`(?i)^(cd|dis[ck])[\s._-]*\d+\b`)
	albums := Group([]*Item{
		item("A/Album/CD1/01.flac", "A", "Album"),
		item("A/Album/CD 2/01.flac", "A", "Album"),
		item("A/Album/Disc.3/01.flac", "a", "ALBUM"),
		item("Loose/x.mp3", "X", "One"),
		item("Loose/y.mp3", "Y", "Two"),
		{Path: "Bad/z.mp3", Error: "unreadable"},
	}, disc)
	if len(albums) != 3 {
		t.Fatalf("got %d albums, want 3", len(albums))
	}
	if a := albums[0]; a.Dir != "A/Album" || len(a.Items) != 3 || a.Mixed {
		t.Errorf("disc folding: %+v", a)
	}
	if !albums[1].Mixed || !albums[2].Mixed {
		t.Error("albums sharing a folder not marked mixed")
	}
	n, tot := albums[0].Items[0].Track()
	if n != 2 || tot != 9 {
		t.Errorf("Track = %d/%d", n, tot)
	}
}

func TestIsSynced(t *testing.T) {
	if !IsSynced("[00:12.34] hello") || IsSynced("hello\nworld") {
		t.Error("IsSynced")
	}
}

func TestAlbumArtistAndCompilations(t *testing.T) {
	comp := []*Item{
		{Path: "Comp/01.flac", Tags: map[string][]string{"ARTIST": {"Artist 1"}, "ALBUM": {"Hits"}, "COMPILATION": {"1"}}},
		{Path: "Comp/02.flac", Tags: map[string][]string{"ARTIST": {"Artist 2"}, "ALBUM": {"Hits"}, "COMPILATION": {"1"}}},
	}
	albums := Group(comp, nil)
	if len(albums) != 1 || albums[0].Mixed || albums[0].AlbumArtist != "Various Artists" {
		t.Fatalf("compilation grouped wrong: %+v", albums)
	}

	feat := &Item{Tags: map[string][]string{"ALBUMARTIST": {"Swedish House Mafia feat. John Martin"}}}
	if got := feat.AlbumArtist(); got != "Swedish House Mafia" {
		t.Errorf("AlbumArtist(feat) = %q", got)
	}
	multi := &Item{Tags: map[string][]string{"ALBUMARTISTS": {"First Artist", "Second Artist"}}}
	if got := multi.AlbumArtist(); got != "First Artist" {
		t.Errorf("AlbumArtist(multi) = %q", got)
	}
	spaced := &Item{Tags: map[string][]string{"ALBUM ARTIST": {"Pentagram"}, "ARTIST": {"Pentagram & Guest"}}}
	if got := spaced.AlbumArtist(); got != "Pentagram" {
		t.Errorf("AlbumArtist(spaced) = %q, want Pentagram", got)
	}
}
