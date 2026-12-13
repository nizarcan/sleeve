package main

import (
	"strings"
	"testing"
	"time"

	"github.com/nizarcan/sleeve/internal/library"
)

func TestMissingGaps(t *testing.T) {
	al := &library.Album{
		AlbumArtist: "Band", Name: "Double",
		Items: []*library.Item{
			{Tags: map[string][]string{"DISCNUMBER": {"1/3"}, "TRACKNUMBER": {"1/2"}}},
			{Tags: map[string][]string{"DISCNUMBER": {"3/3"}, "TRACKNUMBER": {"1/1"}}},
		},
	}
	got := strings.Join(missingGaps(al), ", ")
	if got != "disc 2, 1-2" {
		t.Fatalf("missingGaps = %q, want %q", got, "disc 2, 1-2")
	}

	// Corrupt huge track number must not allocate millions of gaps.
	corrupt := &library.Album{
		Items: []*library.Item{
			{Tags: map[string][]string{"TRACKNUMBER": {"9999999"}}},
		},
	}
	if gaps := missingGaps(corrupt); len(gaps) != 0 {
		t.Fatalf("corrupt track number produced %d gaps", len(gaps))
	}
}

func TestFindDuplicateItemsLengthBoundaryAndCustomKeys(t *testing.T) {
	items := []*library.Item{
		// 179s vs 180s used to miss each other across the /3 bucket boundary (59 vs 60).
		{Path: "a.flac", Length: 179 * time.Second, Tags: map[string][]string{"ARTIST": {"Muse"}, "TITLE": {"Time"}}},
		{Path: "b.mp3", Length: 180 * time.Second, Tags: map[string][]string{"ARTIST": {"Muse"}, "TITLE": {"Time"}}},
		// Farther apart -> distinct.
		{Path: "c.mp3", Length: 240 * time.Second, Tags: map[string][]string{"ARTIST": {"Muse"}, "TITLE": {"Time"}}},
	}
	dupes := findDuplicateItems(items, "")
	if len(dupes) != 1 || len(dupes[0]) != 2 {
		t.Fatalf("dupes = %d groups (%v), want 1 group of 2", len(dupes), dupes)
	}

	// Custom keys must include tracks without a Title tag.
	untagged := []*library.Item{
		{Path: "x.flac", Tags: map[string][]string{"ALBUM": {"Same"}}},
		{Path: "y.flac", Tags: map[string][]string{"ALBUM": {"Same"}}},
	}
	if got := findDuplicateItems(untagged, "album"); len(got) != 1 || len(got[0]) != 2 {
		t.Fatalf("custom key dupes = %v, want 1 group of 2", got)
	}
}
