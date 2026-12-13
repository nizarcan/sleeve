package tidy

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/nizarcan/sleeve/internal/library"
)

var disc = regexp.MustCompile(`(?i)^(cd|dis[ck]|side)[\s._#-]*\d+\b`)

type tags map[string]string

func item(id int64, p string, t tags) *library.Item {
	it := &library.Item{ID: id, Path: p, Tags: map[string][]string{}, BitDepth: 16, SampleRate: 44100}
	for k, v := range t {
		it.Tags[k] = []string{v}
	}
	return it
}

func moves(p *Plan) map[string]string {
	out := map[string]string{}
	for _, r := range p.Releases {
		for _, m := range r.Moves {
			out[m.Src] = m.Dst
		}
	}
	return out
}

func TestClean(t *testing.T) {
	cases := map[string]string{
		"...Like Clockwork (2013)": "Like Clockwork (2013)",
		"Title: Subtitle":          "Title - Subtitle",
		"AC/DC":                    "AC-DC",
		`What? "Now"`:              "What Now",
		"Don’t Stop":               "Don't Stop",
		"trailing dots...":         "trailing dots",
		"":                         "_",
		strings.Repeat("é", 100):   strings.Repeat("é", 75),
	}
	for in, want := range cases {
		if got := Clean(in); got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBuild(t *testing.T) {
	a := tags{"ALBUMARTIST": "Muse", "ALBUM": "Absolution", "DATE": "2003"}
	with := func(base tags, kv ...string) tags {
		out := tags{}
		for k, v := range base {
			out[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			out[kv[i]] = kv[i+1]
		}
		return out
	}
	items := []*library.Item{
		item(1, "dl/Muse - Absolution (2003) [FLAC]/01. intro.flac", with(a, "TITLE", "Intro", "TRACKNUMBER", "1")),
		item(2, "dl/Muse - Absolution (2003) [FLAC]/02. apocalypse.flac", with(a, "TITLE", "Apocalypse Please", "TRACKNUMBER", "2/14")),
		item(3, "dl/Muse - Absolution (2003) [FLAC]/Artwork/hidden-track.flac", with(a, "TITLE", "Hidden", "TRACKNUMBER", "15")),
		item(4, "dl/Muse - Absolution (Deluxe Edition)/01.flac", with(a, "TITLE", "Intro", "TRACKNUMBER", "1")),
		item(5, "dl/Absolution 24bit/01.flac", with(a, "TITLE", "Intro", "TRACKNUMBER", "1")),
		item(6, "Pink Floyd/The Wall/CD1/01.flac", tags{"ALBUMARTIST": "Pink Floyd", "ALBUM": "The Wall", "DATE": "1979", "TITLE": "In the Flesh?", "TRACKNUMBER": "1", "DISCNUMBER": "1"}),
		item(7, "Pink Floyd/The Wall/CD2/01.flac", tags{"ALBUMARTIST": "Pink Floyd", "ALBUM": "The Wall", "DATE": "1979", "TITLE": "Hey You", "TRACKNUMBER": "1", "DISCNUMBER": "2"}),
		item(8, "QOTSA/x/01.mp3", tags{"ARTIST": "Queens of the Stone Age", "ALBUM": "...Like Clockwork", "DATE": "2013", "TITLE": "Keep Your Eyes Peeled", "TRACKNUMBER": "1"}),
		item(9, "Comp/a.mp3", tags{"ARTIST": "X", "ALBUM": "Hits", "COMPILATION": "1", "TITLE": "Same"}),
		item(10, "Comp/b.mp3", tags{"ARTIST": "Y", "ALBUM": "Hits", "COMPILATION": "1", "TITLE": "Same"}),
		item(11, "loose/untagged.mp3", tags{"TITLE": "x"}),
		item(12, "root.mp3", tags{"ALBUM": "A", "TITLE": "r"}),
		item(13, "Done/Album (2001)/01 - Song.flac", tags{"ALBUMARTIST": "Done", "ALBUM": "Album", "DATE": "2001", "TITLE": "Song", "TRACKNUMBER": "1"}),
		item(14, "SHM/Save the World (2011)/01 - Save the World.flac", tags{"ALBUMARTIST": "Swedish House Mafia feat. John Martin", "ALBUM": "Save the World", "DATE": "2011", "TITLE": "Save the World", "TRACKNUMBER": "01"}),
		item(16, "Coldplay/Everyday Life (2019)/19 - x.flac", tags{"ALBUMARTIST": "Coldplay", "ALBUM": "Everyday Life", "DATE": "2019", "TITLE": "ￃﾈkￃﾳ", "TRACKNUMBER": "19"}),
		item(15, "Max Richter/The Blue Notebooks (2004)/01 - Richter - The Blue Notebooks.flac", tags{"ALBUMARTIST": "Max Richter", "ALBUM": "The Blue Notebooks", "YEAR": "2004-02-26", "TITLE": "Richter - The Blue Notebooks", "TRACKNUMBER": "1"}),
	}
	files := []string{
		"dl/Muse - Absolution (2003) [FLAC]/01. intro.lrc",
		"dl/Muse - Absolution (2003) [FLAC]/cover.jpg",
		"dl/Muse - Absolution (2003) [FLAC]/rip.log",
		"dl/Muse - Absolution (2003) [FLAC]/stray.mp3",
	}
	for _, it := range items {
		files = append(files, it.Path)
	}
	sort.Strings(files)
	p := Build(items, files, disc)
	got := moves(p)
	want := map[string]string{
		"dl/Muse - Absolution (2003) [FLAC]/01. intro.flac":            "Muse/Absolution (2003)/01 - Intro.flac",
		"dl/Muse - Absolution (2003) [FLAC]/01. intro.lrc":             "Muse/Absolution (2003)/01 - Intro.lrc",
		"dl/Muse - Absolution (2003) [FLAC]/02. apocalypse.flac":       "Muse/Absolution (2003)/02 - Apocalypse Please.flac",
		"dl/Muse - Absolution (2003) [FLAC]/Artwork/hidden-track.flac": "Muse/Absolution (2003)/15 - Hidden.flac",
		"dl/Muse - Absolution (2003) [FLAC]/cover.jpg":                 "Muse/Absolution (2003)/cover.jpg",
		"dl/Muse - Absolution (Deluxe Edition)/01.flac":                "Muse/Absolution (2003) (Deluxe Edition)/01 - Intro.flac",
		"dl/Absolution 24bit/01.flac":                                  "Muse/Absolution (2003) [FLAC 16-44.1]/01 - Intro.flac",
		"Pink Floyd/The Wall/CD1/01.flac":                              "Pink Floyd/The Wall (1979)/1-01 - In the Flesh.flac",
		"Pink Floyd/The Wall/CD2/01.flac":                              "Pink Floyd/The Wall (1979)/2-01 - Hey You.flac",
		"QOTSA/x/01.mp3":                                               "Queens of the Stone Age/Like Clockwork (2013)/01 - Keep Your Eyes Peeled.mp3",
		"Comp/a.mp3":                                                   "Various Artists/Hits/Same.mp3",
		"Comp/b.mp3":                                                   "Various Artists/Hits/Same (2).mp3",
		"Coldplay/Everyday Life (2019)/19 - x.flac":                    "Coldplay/Everyday Life (2019)/19 - Èkó.flac",
		"SHM/Save the World (2011)/01 - Save the World.flac":           "Swedish House Mafia/Save the World (2011)/01 - Save the World.flac",
	}
	for src, dst := range want {
		if got[src] != dst {
			t.Errorf("%s\n  got  %q\n  want %q", src, got[src], dst)
		}
	}
	for src := range got {
		if _, ok := want[src]; !ok {
			t.Errorf("unexpected move %s -> %s", src, got[src])
		}
	}
	notes := map[string]string{}
	for _, n := range p.Notes {
		notes[n.Path] = n.Kind
	}
	for path, kind := range map[string]string{"loose/untagged.mp3": "untagged", "root.mp3": "library_root",
		"dl/Muse - Absolution (2003) [FLAC]/stray.mp3": "audio_not_indexed",
		"Coldplay/Everyday Life (2019)/19 - x.flac":    "garbled_tag"} {
		if notes[path] != kind {
			t.Errorf("note %s = %q, want %q", path, notes[path], kind)
		}
	}

	// Applying the plan's result again plans nothing.
	var after []*library.Item
	for _, it := range items {
		c := *it
		if d, ok := got[it.Path]; ok {
			c.Path = d
		}
		after = append(after, &c)
	}
	if again := Build(after, nil, disc); len(again.Releases) != 0 {
		t.Errorf("rerun plans %d releases: %+v", len(again.Releases), again.Releases)
	}
}

func write(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func exists(root, rel string) bool {
	_, err := os.Lstat(filepath.Join(root, rel))
	return err == nil
}

func TestApplyUndo(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{"src/a.flac": "a", "src/b.flac": "b", "taken/x.flac": "x"})
	p := &Plan{Releases: []Release{{Source: "src", Dest: "dst", Moves: []Move{{"src/a.flac", "dst/01 - A.flac"}, {"src/b.flac", "dst/02 - B.flac"}}}}}

	var log bytes.Buffer
	var seen []Move
	n, err := Apply(root, p, &log, func(m Move) error { seen = append(seen, m); return nil })
	if err != nil || n != 2 || len(seen) != 2 {
		t.Fatalf("Apply = %d, %v (callbacks %d)", n, err, len(seen))
	}
	if exists(root, "src") || !exists(root, "dst/02 - B.flac") {
		t.Error("files not moved or empty source not pruned")
	}
	if n, err := Undo(root, bytes.NewReader(log.Bytes()), nil); err != nil || n != 2 {
		t.Fatalf("Undo = %d, %v", n, err)
	}
	if !exists(root, "src/a.flac") || exists(root, "dst") {
		t.Error("undo did not restore")
	}

	bad := &Plan{Releases: []Release{{Moves: []Move{{"src/a.flac", "taken/x.flac"}, {"gone.flac", "y.flac"}}}}}
	if err := Check(root, bad); err == nil || !strings.Contains(err.Error(), "destination taken") || !strings.Contains(err.Error(), "missing source") {
		t.Errorf("Check = %v", err)
	}
	if _, err := Apply(root, bad, &log, nil); err == nil || !exists(root, "src/a.flac") {
		t.Error("Apply ran a plan that failed pre-flight")
	}
}

func TestLean(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{
		"A/Album/01 - X.flac":     "a",
		"A/Album/01 - X.lrc":      "l",
		"A/Album/orphan.lrc":      "l",
		"A/Album/Folder.jpg":      "small",
		"A/Album/Scans/Front.jpg": "a bigger front image",
		"A/Album/proof.jpg":       "p",
		"A/Album/rip.log":         "log",
		"A/Album/info.nfo":        "nfo",
		"A/Album/keep.txt":        "k",
		"B/Rip/image.flac":        "f",
		"B/Rip/image.cue":         "FILE \"image.flac\" WAVE\n  TRACK 01 AUDIO\n  TRACK 02 AUDIO\n",
		"B/Rip/notes.txt":         "n",
		"C/NoCover/01.mp3":        "m",
		"junk-at-root.txt":        "j",
		".hidden/file":            "h",
	})
	snap, err := Take(root, nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	lp := PlanLean(root, snap, []string{"keep.txt"})
	sort.Strings(lp.Delete)
	want := []string{"A/Album/Scans/Front.jpg", "A/Album/info.nfo", "A/Album/orphan.lrc", "A/Album/proof.jpg", "A/Album/rip.log", "junk-at-root.txt"}
	if strings.Join(lp.Delete, ",") != strings.Join(want, ",") {
		t.Errorf("delete = %v\nwant     %v", lp.Delete, want)
	}
	if len(lp.Renames) != 1 || lp.Renames[0] != (Rename{"A/Album/Folder.jpg", "A/Album/cover.jpg"}) {
		t.Errorf("renames = %v", lp.Renames)
	}
	if len(lp.Rips) != 1 || lp.Rips[0] != "B/Rip" {
		t.Errorf("rips = %v", lp.Rips)
	}
	if len(lp.NoCover) != 1 || lp.NoCover[0] != "C/NoCover" {
		t.Errorf("no cover = %v", lp.NoCover)
	}
	if err := ApplyLean(root, lp, nil); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"A/Album/cover.jpg", "A/Album/01 - X.lrc", "A/Album/keep.txt", "B/Rip/notes.txt", ".hidden/file"} {
		if !exists(root, rel) {
			t.Errorf("%s was removed", rel)
		}
	}
	if exists(root, "A/Album/Scans") {
		t.Error("emptied Scans/ not pruned")
	}
}

func age(t *testing.T, root string, d time.Duration) {
	t.Helper()
	old := time.Now().Add(-d)
	filepath.Walk(root, func(p string, _ os.FileInfo, err error) error {
		if err == nil {
			os.Chtimes(p, old, old)
		}
		return nil
	})
}

func TestSettle(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{
		"Done/Album/01.flac":     "a",
		"Done/Album/junk.nfo":    "j",
		"Done/Album/Scans/x.jpg": "s",
	})
	age(t, root, time.Hour)
	// A second album is still being copied: fresh files, its cover not yet followed by audio.
	write(t, root, map[string]string{
		"Copying/Album/cover.jpg": "c",
		"Copying/Album/01.flac":   "a",
		"Copying/Album/info.nfo":  "n",
	})

	snap, err := Take(root, nil, time.Minute, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Busy("Copying/Album") || !snap.Busy("Copying") || snap.Busy("Done/Album") || !snap.Busy(".") {
		t.Fatalf("busy = %v", snap.busy)
	}
	lp := PlanLean(root, snap, nil)
	sort.Strings(lp.Delete)
	if strings.Join(lp.Delete, ",") != "Done/Album/Scans/x.jpg,Done/Album/junk.nfo" {
		t.Errorf("lean touched a busy album or missed a settled one: %v", lp.Delete)
	}
	if len(lp.Busy) != 1 || lp.Busy[0] != "Copying/Album" {
		t.Errorf("busy albums = %v", lp.Busy)
	}

	p := &Plan{Releases: []Release{{Source: "Copying/Album", Dest: "A/Album (2020)"}, {Source: "Done/Album", Dest: "B/Album (2020)"}}}
	kept, waiting := p.Settled(snap)
	if waiting != 1 || len(kept.Releases) != 1 || kept.Releases[0].Source != "Done/Album" {
		t.Errorf("Settled = %+v, %d", kept.Releases, waiting)
	}

	snap.Allow([]string{"Copying/Album"})
	if snap.Busy("Copying/Album") {
		t.Error("Allow kept our own folder busy")
	}
	if zero, _ := Take(root, nil, 0, nil); zero.Busy(".") {
		t.Error("settle 0 should mark nothing busy")
	}

	// A folder whose change was ours is not busy; a later change by someone else is.
	os.Remove(filepath.Join(root, "Copying/Album/info.nfo"))
	info, _ := os.Stat(filepath.Join(root, "Copying/Album"))
	old := time.Now().Add(-time.Hour)
	for _, f := range []string{"Copying/Album/cover.jpg", "Copying/Album/01.flac"} {
		os.Chtimes(filepath.Join(root, f), old, old)
	}
	ours := map[string]time.Time{"Copying/Album": info.ModTime()}
	if s, _ := Take(root, nil, time.Minute, ours); s.Busy("Copying/Album") {
		t.Error("our own deletion kept the album busy")
	}
	write(t, root, map[string]string{"Copying/Album/02.flac": "b"})
	if s, _ := Take(root, nil, time.Minute, ours); !s.Busy("Copying/Album") {
		t.Error("a new file after our change was not seen")
	}
}

func TestBuildSkipsMixedFolderAndHandlesCaseCollisions(t *testing.T) {
	items := []*library.Item{
		item(1, "Inbox/a.flac", tags{"ALBUMARTIST": "Artist A", "ALBUM": "Album One", "TITLE": "One", "TRACKNUMBER": "1"}),
		item(2, "Inbox/b.flac", tags{"ALBUMARTIST": "Artist B", "ALBUM": "Album Two", "TITLE": "Two", "TRACKNUMBER": "1"}),
		item(3, "Src1/01.flac", tags{"ALBUMARTIST": "Band", "ALBUM": "Record", "DATE": "2020", "TITLE": "Song", "TRACKNUMBER": "1"}),
		item(4, "Src2/01.flac", tags{"ALBUMARTIST": "band", "ALBUM": "record", "DATE": "2020", "TITLE": "Song", "TRACKNUMBER": "1"}),
	}
	p := Build(items, nil, disc)
	if len(p.Releases) != 2 {
		t.Fatalf("releases = %d, want 2 (Inbox mixed skipped, Src1/Src2 disambiguated)", len(p.Releases))
	}
	if p.Releases[0].Dest == p.Releases[1].Dest || strings.EqualFold(p.Releases[0].Dest, p.Releases[1].Dest) {
		t.Fatalf("case-insensitive collision not disambiguated: %q vs %q", p.Releases[0].Dest, p.Releases[1].Dest)
	}
	foundMixed := false
	for _, n := range p.Notes {
		if n.Kind == "mixed_folder" && n.Path == "Inbox" {
			foundMixed = true
		}
	}
	if !foundMixed {
		t.Errorf("missing mixed_folder note for Inbox: %+v", p.Notes)
	}
}

func TestApplyChainsAndSwaps(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{
		"album/01.flac": "one",
		"album/02.flac": "two",
		"swap/a.flac":   "alpha",
		"swap/b.flac":   "beta",
	})
	p := &Plan{Releases: []Release{
		{Source: "album", Dest: "album", Moves: []Move{
			{"album/01.flac", "album/02.flac"},
			{"album/02.flac", "album/03.flac"},
		}},
		{Source: "swap", Dest: "swap", Moves: []Move{
			{"swap/a.flac", "swap/b.flac"},
			{"swap/b.flac", "swap/a.flac"},
		}},
	}}
	var log bytes.Buffer
	n, err := Apply(root, p, &log, nil)
	if err != nil || n != 4 {
		t.Fatalf("Apply = %d, %v; want 4", n, err)
	}
	readStr := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		return string(b)
	}
	if readStr("album/02.flac") != "one" || readStr("album/03.flac") != "two" {
		t.Fatal("chain move corrupted files")
	}
	if readStr("swap/a.flac") != "beta" || readStr("swap/b.flac") != "alpha" {
		t.Fatal("swap move corrupted files")
	}
	if _, err := Undo(root, bytes.NewReader(log.Bytes()), nil); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if readStr("album/01.flac") != "one" || readStr("album/02.flac") != "two" ||
		readStr("swap/a.flac") != "alpha" || readStr("swap/b.flac") != "beta" {
		t.Fatal("Undo did not restore original files")
	}
}

func TestLeanNestedAlbumIsolationAndCustomConfig(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{
		"Artist/Album/01.tak":                "custom-audio",
		"Artist/Album/Bonus/01.flac":         "bonus-audio",
		"Artist/Album/Bonus/Scans/Front.jpg": "bonus-cover",
		"Artist/Album/Folder.jpg":            "main-cover",
	})
	snap, err := Take(root, nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	lp := PlanLeanWith(root, snap, LeanOptions{
		AudioExts:     map[string]bool{".flac": true, ".tak": true},
		CoverFilename: "folder.jpg",
	})
	if len(lp.Delete) != 0 {
		t.Errorf("unexpected deletes (custom .tak audio or nested cover deleted?): %v", lp.Delete)
	}
	if len(lp.Renames) != 2 {
		t.Fatalf("renames = %+v, want 2 (one per album)", lp.Renames)
	}
	if err := ApplyLean(root, lp, nil); err != nil {
		t.Fatalf("ApplyLean: %v", err)
	}
	if !exists(root, "Artist/Album/folder.jpg") || !exists(root, "Artist/Album/Bonus/folder.jpg") || !exists(root, "Artist/Album/01.tak") {
		t.Error("expected folder.jpg in both albums and custom .tak preserved")
	}
}

func TestSnapshotBusyBinarySearchEdgeCase(t *testing.T) {
	// '-' (45) sorts before '/' (47), so "A-B" sits between "A" and "A/sub".
	s := &Snapshot{busy: []string{"A-B", "A/sub", "Z"}}
	if !s.Busy("A") {
		t.Error("Busy(A) missed A/sub when A-B intervened")
	}
	if s.Busy("B") {
		t.Error("Busy(B) false positive")
	}
	if !s.Busy("A-B") || !s.Busy("Z") || !s.Busy(".") {
		t.Error("Busy exact/root check failed")
	}
}

func TestBuildSkipsUnsplitRips(t *testing.T) {
	items := []*library.Item{
		item(1, "Athena - Holigan/Athena - Holigan.flac", tags{"ARTIST": "Marilyn Manson", "ALBUM": "The Beautiful People", "DATE": "1997", "TITLE": "Holigan"}),
		item(2, "MultiRip/CD1/disc1.flac", tags{"ARTIST": "Band", "ALBUM": "Live", "DATE": "2005", "TITLE": "Disc 1"}),
		item(3, "Normal/01.flac", tags{"ALBUMARTIST": "Normal", "ALBUM": "Record", "DATE": "2020", "TITLE": "Track", "TRACKNUMBER": "1"}),
	}
	files := []string{
		"Athena - Holigan/Athena - Holigan.cue",
		"Athena - Holigan/Athena - Holigan.flac",
		"MultiRip/CD1/disc1.cue",
		"MultiRip/CD1/disc1.flac",
		"Normal/01.flac",
	}
	p := BuildWith(items, files, BuildOptions{
		Disc: disc,
		Rips: map[string]bool{
			"Athena - Holigan": true,
			"MultiRip/CD1":     true,
		},
	})
	got := moves(p)
	if len(got) != 1 || got["Normal/01.flac"] != "Normal/Record (2020)/01 - Track.flac" {
		t.Fatalf("unexpected moves: %+v", got)
	}
	notes := map[string]string{}
	for _, n := range p.Notes {
		notes[n.Path] = n.Kind
	}
	for _, want := range []string{"Athena - Holigan", "MultiRip"} {
		if notes[want] != "unsplit_rip" {
			t.Errorf("note[%q] = %q, want unsplit_rip", want, notes[want])
		}
	}
}

func TestBuildEmptyTitleIdempotent(t *testing.T) {
	items := []*library.Item{
		item(1, "Duman/Darmaduman (2013)/06. Duman - Akibet.mp3", tags{"ALBUMARTIST": "Duman", "ALBUM": "Darmaduman", "DATE": "2013", "TRACKNUMBER": "6"}),
		item(2, "Duman/Darmaduman (2013)/07 - Already Prefixed.mp3", tags{"ALBUMARTIST": "Duman", "ALBUM": "Darmaduman", "DATE": "2013", "TRACKNUMBER": "7"}),
		item(3, "Duman/Darmaduman (2013)/1000 In The Eastland.mp3", tags{"ALBUMARTIST": "Duman", "ALBUM": "Darmaduman", "DATE": "2013", "TRACKNUMBER": "2"}),
		item(4, "Duman/Darmaduman (2013)/08.mp3", tags{"ALBUMARTIST": "Duman", "ALBUM": "Darmaduman", "DATE": "2013", "TRACKNUMBER": "8"}),
		item(5, "Multi/Album/CD1/1-01 - First.flac", tags{"ALBUMARTIST": "Multi", "ALBUM": "Album", "DATE": "2020", "DISCNUMBER": "1", "TRACKNUMBER": "1"}),
		item(6, "Multi/Album/CD2/02. Second.flac", tags{"ALBUMARTIST": "Multi", "ALBUM": "Album", "DATE": "2020", "DISCNUMBER": "2", "TRACKNUMBER": "2"}),
	}
	p := Build(items, nil, disc)
	got := moves(p)
	want := map[string]string{
		"Duman/Darmaduman (2013)/06. Duman - Akibet.mp3":   "Duman/Darmaduman (2013)/06 - Duman - Akibet.mp3",
		"Duman/Darmaduman (2013)/1000 In The Eastland.mp3": "Duman/Darmaduman (2013)/02 - 1000 In The Eastland.mp3",
		"Duman/Darmaduman (2013)/08.mp3":                   "Duman/Darmaduman (2013)/08 - 08.mp3",
		"Multi/Album/CD1/1-01 - First.flac":                "Multi/Album (2020)/1-01 - First.flac",
		"Multi/Album/CD2/02. Second.flac":                  "Multi/Album (2020)/2-02 - Second.flac",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d moves %+v, want %d %+v", len(got), got, len(want), want)
	}
	for src, dst := range want {
		if got[src] != dst {
			t.Errorf("%s -> %q, want %q", src, got[src], dst)
		}
	}

	// Second pass must be a complete no-op (no repeated "06 - 06 - ...").
	var after []*library.Item
	for _, it := range items {
		c := *it
		if dst, ok := got[it.Path]; ok {
			c.Path = dst
		}
		after = append(after, &c)
	}
	if again := Build(after, nil, disc); len(again.Releases) != 0 {
		t.Fatalf("rerun planned moves for empty-title tracks: %+v", again.Releases)
	}
}
