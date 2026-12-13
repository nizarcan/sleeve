package split

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

	"go.senan.xyz/taglib"
	"golang.org/x/text/encoding/charmap"
)

func TestParseCue(t *testing.T) {
	src := "\xef\xbb\xbfREM GENRE \"Rock\"\nREM DATE 2018\nPERFORMER \"MGMT\"\nTITLE \"Little Dark Age\"\n" +
		"FILE \"image.flac\" WAVE\n  TRACK 01 AUDIO\n    TITLE \"A1. She Works Out Too Much\"\n    INDEX 01 00:00:00\n" +
		"  TRACK 02 AUDIO\n    TITLE \"Little Dark Age\"\n    PERFORMER \"MGMT feat. X\"\n    ISRC USSM11706111\n" +
		"    INDEX 00 04:37:50\n    INDEX 01 04:38:00\n"
	c, err := ParseCue([]byte(src), "")
	if err != nil {
		t.Fatal(err)
	}
	if c.Performer != "MGMT" || c.Title != "Little Dark Age" || c.Year != 2018 || c.Genre != "Rock" || len(c.Files) != 1 {
		t.Errorf("album fields: %+v", c)
	}
	if t2 := c.Tracks[1]; t2.Frames != (4*60+38)*75 || t2.Performer != "MGMT feat. X" || t2.ISRC != "USSM11706111" {
		t.Errorf("track 2: %+v", t2)
	}

	cyr, _ := charmap.Windows1251.NewEncoder().String("PERFORMER \"Кино\"\nTITLE \"Группа крови\"\nFILE \"a.flac\" WAVE\nTRACK 01 AUDIO\nINDEX 01 00:00:00\n")
	if _, err := ParseCue([]byte(cyr), ""); err == nil {
		t.Error("non-UTF-8 cue accepted without --encoding")
	}
	c, err = ParseCue([]byte(cyr), "windows-1251")
	if err != nil || c.Performer != "Кино" || c.Title != "Группа крови" {
		t.Errorf("cp1251: %v %+v", err, c)
	}

	// Non-leading year in REM DATE and duplicate FILE entries.
	varDate := "REM DATE \"May 2019\"\nPERFORMER \"P\"\nTITLE \"T\"\nFILE \"a.flac\" WAVE\nTRACK 01 AUDIO\nINDEX 01 00:00:00\nFILE \"a.flac\" WAVE\nTRACK 02 AUDIO\nINDEX 01 00:01:00\n"
	c, err = ParseCue([]byte(varDate), "")
	if err != nil || c.Year != 2019 || len(c.Files) != 1 {
		t.Errorf("varDate/dupFiles: err=%v year=%d files=%v", err, c.Year, c.Files)
	}
}

func run(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", name, err, out)
	}
}

func TestSplit(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	root := t.TempDir()
	rip := filepath.Join(root, "Downloads", "Some Rip")
	os.MkdirAll(rip, 0o755)
	// 7 s of tone, 16-bit 44.1 kHz; tracks at 0, 2.5 s (pregap from 2 s) and 5 s.
	run(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=7",
		"-c:a", "flac", "-sample_fmt", "s16", filepath.Join(rip, "image.flac"))
	cue := "PERFORMER \"Tester\"\nTITLE \"Tones\"\nREM DATE 2024\nFILE \"Original Name.flac\" WAVE\n" +
		"  TRACK 01 AUDIO\n    TITLE \"A1. First\"\n    INDEX 01 00:00:00\n" +
		"  TRACK 02 AUDIO\n    TITLE \"A2. Second: Part\"\n    INDEX 00 00:02:00\n    INDEX 01 00:02:37\n" +
		"  TRACK 03 AUDIO\n    TITLE \"B1. Third\"\n    INDEX 01 00:05:00\n"
	os.WriteFile(filepath.Join(rip, "image.cue"), []byte(cue), 0o644)
	os.WriteFile(filepath.Join(rip, "rip.log"), []byte("log"), 0o644)

	opt := Options{Root: root, Dir: "Downloads/Some Rip", Strip: regexp.MustCompile(`^[A-D]\d+\.\s*`),
		Originals: filepath.Join(t.TempDir(), "originals")}
	res, err := Run(context.Background(), opt)
	if err != nil {
		t.Fatal(err)
	}
	if res.Dest != "Tester/Tones (2024)" || len(res.Tracks) != 3 || res.Tracks[1] != "02 - Second - Part.flac" {
		t.Fatalf("result: %+v", res)
	}
	dest := filepath.Join(root, "Tester", "Tones (2024)")
	tags, err := taglib.ReadTags(filepath.Join(dest, "02 - Second - Part.flac"))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"TITLE": "Second: Part", "ALBUMARTIST": "Tester", "ALBUM": "Tones", "TRACKNUMBER": "2", "TRACKTOTAL": "3", "DATE": "2024"} {
		if len(tags[k]) == 0 || tags[k][0] != v {
			t.Errorf("tag %s = %v, want %q", k, tags[k], v)
		}
	}
	// Track 1 keeps track 2's pregap: 2.49 s; track 3 runs to the end.
	p1, _ := taglib.ReadProperties(filepath.Join(dest, "01 - First.flac"))
	p3, _ := taglib.ReadProperties(filepath.Join(dest, "03 - Third.flac"))
	if p1.Length.Milliseconds() < 2400 || p1.Length.Milliseconds() > 2600 || p3.Length.Milliseconds() < 1900 || p3.Length.Milliseconds() > 2100 {
		t.Errorf("lengths: %v %v", p1.Length, p3.Length)
	}
	if _, err := os.Stat(filepath.Join(opt.Originals, "Downloads", "Some Rip", "image.flac")); err != nil {
		t.Error("original audio not moved out")
	}
	if _, err := os.Stat(filepath.Join(rip, "rip.log")); err != nil {
		t.Error("leftovers should stay for tidy")
	}
	if _, err := Run(context.Background(), Options{Root: root, Dir: "Tester/Tones (2024)", Originals: opt.Originals}); err == nil {
		t.Error("split of a folder without a cue succeeded")
	}
	if _, err := Run(context.Background(), Options{Root: root, Dir: "Tester/Tones (2024)", Originals: filepath.Join(root, "originals")}); err == nil {
		t.Error("originals inside library was accepted")
	}
}
