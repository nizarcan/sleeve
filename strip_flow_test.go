package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"go.senan.xyz/taglib"

	"github.com/nizarcan/sleeve/internal/testlib"
)

func embedImages(t *testing.T, path string, imgs ...[]byte) {
	t.Helper()
	for i, data := range imgs {
		if len(data) == 0 {
			t.Fatalf("empty embedded image for %s", path)
		}
		var err error
		if i == 0 {
			err = taglib.WriteImage(path, data)
		} else {
			err = taglib.WriteImageOptions(path, data, i, "Back Cover", "test image", "")
		}
		if err != nil {
			t.Fatalf("embed image %d in %s: %v", i, path, err)
		}
	}
}

func imageStats(t *testing.T, path string) (count int, size int64) {
	t.Helper()
	props, err := taglib.ReadProperties(path)
	if err != nil {
		t.Fatalf("ReadProperties(%s): %v", path, err)
	}
	for i := range len(props.Images) {
		b, err := taglib.ReadImageOptions(path, i)
		if err != nil {
			t.Fatalf("ReadImageOptions(%s, %d): %v", path, i, err)
		}
		size += int64(len(b))
	}
	return len(props.Images), size
}

func readAudioTags(t *testing.T, path string) map[string][]string {
	t.Helper()
	tags, err := taglib.ReadTags(path)
	if err != nil {
		t.Fatalf("ReadTags(%s): %v", path, err)
	}
	return tags
}

func readFileBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func loggedReclaimed(t *testing.T, logs string) int64 {
	t.Helper()
	re := regexp.MustCompile(`reclaimed_bytes=(\d+)`)
	matches := re.FindAllStringSubmatch(logs, -1)
	if len(matches) == 0 {
		t.Fatalf("no reclaimed_bytes in logs:\n%s", logs)
	}
	n, err := strconv.ParseInt(matches[len(matches)-1][1], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestStripEmbeddedDryRun(t *testing.T) {
	root := t.TempDir()
	flac := testlib.Track(t, root, "Artist/Album One/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Album One", "TITLE": "One", "TRACKNUMBER": "1", "DATE": "2020"})
	mp3 := testlib.Track(t, root, "Artist/Album One/02.mp3",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Album One", "TITLE": "Two", "TRACKNUMBER": "2", "DATE": "2020"})
	embedImages(t, flac, img(t, 800, 800, true))
	embedImages(t, mp3, img(t, 600, 600, false))

	a := newApp(t, root)
	a.cfg.Art.MaxWidth = 400
	ctx := context.Background()
	if err := cmdScan(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	beforeFlac := readFileBytes(t, flac)
	beforeMP3 := readFileBytes(t, mp3)
	flacTags := readAudioTags(t, flac)
	mp3Tags := readAudioTags(t, mp3)
	flacImgs, flacBytes := imageStats(t, flac)
	mp3Imgs, mp3Bytes := imageStats(t, mp3)

	logs := captureLogs(t)
	if err := cmdStripEmbedded(ctx, a, nil); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "Artist/Album One/cover.jpg")); !os.IsNotExist(err) {
		t.Fatalf("dry run created cover.jpg: %v", err)
	}
	if !bytes.Equal(beforeFlac, readFileBytes(t, flac)) || !bytes.Equal(beforeMP3, readFileBytes(t, mp3)) {
		t.Fatal("dry run modified audio files")
	}
	if n, _ := imageStats(t, flac); n != flacImgs {
		t.Errorf("dry run flac images = %d, want %d", n, flacImgs)
	}
	if n, _ := imageStats(t, mp3); n != mp3Imgs {
		t.Errorf("dry run mp3 images = %d, want %d", n, mp3Imgs)
	}
	if !reflect.DeepEqual(flacTags, readAudioTags(t, flac)) || !reflect.DeepEqual(mp3Tags, readAudioTags(t, mp3)) {
		t.Fatal("dry run changed tags")
	}
	items, _, err := a.load()
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Images == 0 {
			t.Errorf("dry run updated index images for %s", it.Path)
		}
	}

	out := logs.String()
	wantSummary := fmt.Sprintf("extracted=1 tracks=2 compacted=0 images=2 image_bytes=%d reclaimed_bytes=", flacBytes+mp3Bytes)
	for _, want := range []string{
		"strip-embedded would extract", "strip-embedded would strip",
		"dry_run=true", wantSummary, "skipped=0 errors=0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("dry run logs missing %q:\n%s", want, out)
		}
	}
	if loggedReclaimed(t, out) <= 0 {
		t.Errorf("dry run did not report reclaimed bytes:\n%s", out)
	}

	// Explicit --dry-run is also a safe no-op.
	logs.Reset()
	if err := cmdStripEmbedded(ctx, a, []string{"--dry-run"}); err != nil {
		t.Fatalf("explicit --dry-run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "Artist/Album One/cover.jpg")); !os.IsNotExist(err) {
		t.Fatal("explicit --dry-run created cover.jpg")
	}
	if !bytes.Equal(beforeFlac, readFileBytes(t, flac)) || !bytes.Equal(beforeMP3, readFileBytes(t, mp3)) {
		t.Fatal("explicit --dry-run modified audio files")
	}
}

func TestStripEmbeddedApply(t *testing.T) {
	root := t.TempDir()
	flac := testlib.Track(t, root, "Artist/Album One/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Album One", "TITLE": "One", "TRACKNUMBER": "1", "DATE": "2020"})
	mp3 := testlib.Track(t, root, "Artist/Album One/02.mp3",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Album One", "TITLE": "Two", "TRACKNUMBER": "2", "DATE": "2020"})
	embedImages(t, flac, img(t, 800, 800, true))
	embedImages(t, mp3, img(t, 600, 600, false))

	a := newApp(t, root)
	a.cfg.Art.MaxWidth = 400
	a.cfg.Art.Quality = 85
	ctx := context.Background()
	if err := cmdScan(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	flacTags := readAudioTags(t, flac)
	mp3Tags := readAudioTags(t, mp3)
	beforeFlac := readFileBytes(t, flac)
	beforeMP3 := readFileBytes(t, mp3)
	_, flacBytesBefore := imageStats(t, flac)
	_, mp3BytesBefore := imageStats(t, mp3)

	logs := captureLogs(t)
	if err := cmdStripEmbedded(ctx, a, nil); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	predictedReclaimed := loggedReclaimed(t, logs.String())
	logs.Reset()
	if err := cmdStripEmbedded(ctx, a, []string{"--apply"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	actualReclaimed := int64(len(beforeFlac) - len(readFileBytes(t, flac)) + len(beforeMP3) - len(readFileBytes(t, mp3)))
	if actualReclaimed != predictedReclaimed {
		t.Errorf("actual reclaimed audio bytes = %d, dry-run predicted %d", actualReclaimed, predictedReclaimed)
	}

	cover := filepath.Join(root, "Artist/Album One/cover.jpg")
	coverBytes := readFileBytes(t, cover)
	cfg, format, err := image.DecodeConfig(bytes.NewReader(coverBytes))
	if err != nil {
		t.Fatalf("decode sidecar: %v", err)
	}
	if format != "jpeg" || cfg.Width != 400 || cfg.Height != 400 {
		t.Errorf("sidecar = %s %dx%d, want jpeg 400x400", format, cfg.Width, cfg.Height)
	}
	if len(readFileBytes(t, flac)) >= len(beforeFlac) || len(readFileBytes(t, mp3)) >= len(beforeMP3) {
		t.Errorf("embedded audio files did not shrink: flac %d -> %d, mp3 %d -> %d",
			len(beforeFlac), len(readFileBytes(t, flac)), len(beforeMP3), len(readFileBytes(t, mp3)))
	}
	if n, _ := imageStats(t, flac); n != 0 {
		t.Errorf("flac images after apply = %d, want 0", n)
	}
	if n, _ := imageStats(t, mp3); n != 0 {
		t.Errorf("mp3 images after apply = %d, want 0", n)
	}
	if !reflect.DeepEqual(flacTags, readAudioTags(t, flac)) {
		t.Errorf("flac tags changed: %v -> %v", flacTags, readAudioTags(t, flac))
	}
	if !reflect.DeepEqual(mp3Tags, readAudioTags(t, mp3)) {
		t.Errorf("mp3 tags changed: %v -> %v", mp3Tags, readAudioTags(t, mp3))
	}

	// The index is refreshed for the rewritten files.
	items, _, err := a.load()
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		p := filepath.Join(root, filepath.FromSlash(it.Path))
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if it.Images != 0 || it.Mtime != info.ModTime().UnixNano() || it.Size != info.Size() {
			t.Errorf("index after apply for %s = images=%d mtime=%d size=%d; disk mtime=%d size=%d",
				it.Path, it.Images, it.Mtime, it.Size, info.ModTime().UnixNano(), info.Size())
		}
	}
	out := logs.String()
	wantSummary := fmt.Sprintf("existing_sidecar=0 extracted=1 tracks=2 compacted=0 images=2 image_bytes=%d reclaimed_bytes=%d skipped=0 errors=0",
		flacBytesBefore+mp3BytesBefore, predictedReclaimed)
	for _, want := range []string{
		"strip-embedded extracted", "strip-embedded stripped", "dry_run=false",
		wantSummary,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("apply logs missing %q:\n%s", want, out)
		}
	}

	// A normal scan sees the new stats as current, and a second apply is a no-op.
	if err := cmdScan(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	coverBefore := readFileBytes(t, cover)
	flacBefore := readFileBytes(t, flac)
	mp3Before := readFileBytes(t, mp3)
	if err := cmdStripEmbedded(ctx, a, []string{"--apply"}); err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if !bytes.Equal(coverBefore, readFileBytes(t, cover)) || !bytes.Equal(flacBefore, readFileBytes(t, flac)) || !bytes.Equal(mp3Before, readFileBytes(t, mp3)) {
		t.Fatal("second apply changed files")
	}

	logs.Reset()
	if err := cmdStripEmbedded(ctx, a, nil); err != nil {
		t.Fatalf("idempotent dry run: %v", err)
	}
	out = logs.String()
	if !strings.Contains(out, "albums=1 existing_sidecar=0 extracted=0 tracks=0 compacted=0 images=0 image_bytes=0 reclaimed_bytes=0 skipped=1 errors=0") {
		t.Errorf("idempotent dry-run summary:\n%s", out)
	}
}

func TestStripEmbeddedExistingSidecarUntouched(t *testing.T) {
	root := t.TempDir()
	flac := testlib.Track(t, root, "Artist/Album Side/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Album Side", "TITLE": "One"})
	embedImages(t, flac, img(t, 800, 800, true))
	sidecar := filepath.Join(root, "Artist/Album Side/cover.jpg")
	existing := img(t, 350, 350, false)
	if err := os.WriteFile(sidecar, existing, 0o644); err != nil {
		t.Fatal(err)
	}

	a := newApp(t, root)
	ctx := context.Background()
	if err := cmdScan(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	tags := readAudioTags(t, flac)
	logs := captureLogs(t)
	if err := cmdStripEmbedded(ctx, a, []string{"--apply"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := readFileBytes(t, sidecar); !bytes.Equal(existing, got) {
		t.Error("existing sidecar was modified")
	}
	if n, _ := imageStats(t, flac); n != 0 {
		t.Errorf("images after apply = %d, want 0", n)
	}
	if !reflect.DeepEqual(tags, readAudioTags(t, flac)) {
		t.Error("tags changed")
	}
	out := logs.String()
	for _, want := range []string{"existing_sidecar=1 extracted=0 tracks=1 compacted=0 images=1", "skipped=0 errors=0"} {
		if !strings.Contains(out, want) {
			t.Errorf("logs missing %q:\n%s", want, out)
		}
	}
}

func TestStripEmbeddedInvalidImageBlocksAlbum(t *testing.T) {
	root := t.TempDir()
	bad := testlib.Track(t, root, "Artist/Album Bad/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Album Bad", "TITLE": "One"})
	good := testlib.Track(t, root, "Artist/Album Bad/02.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Album Bad", "TITLE": "Two"})
	embedImages(t, bad, img(t, 100, 100, false)) // too small for min_width 300
	embedImages(t, good, img(t, 800, 800, true))

	a := newApp(t, root)
	ctx := context.Background()
	if err := cmdScan(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	beforeBad := readFileBytes(t, bad)
	beforeGood := readFileBytes(t, good)
	tagsBad := readAudioTags(t, bad)
	tagsGood := readAudioTags(t, good)

	logs := captureLogs(t)
	if err := cmdStripEmbedded(ctx, a, []string{"--apply"}); err == nil {
		t.Fatal("apply succeeded with invalid embedded image")
	}
	if _, err := os.Stat(filepath.Join(root, "Artist/Album Bad/cover.jpg")); !os.IsNotExist(err) {
		t.Fatalf("invalid image still created cover: %v", err)
	}
	if !bytes.Equal(beforeBad, readFileBytes(t, bad)) || !bytes.Equal(beforeGood, readFileBytes(t, good)) {
		t.Fatal("invalid extraction stripped audio files")
	}
	if !reflect.DeepEqual(tagsBad, readAudioTags(t, bad)) || !reflect.DeepEqual(tagsGood, readAudioTags(t, good)) {
		t.Fatal("tags changed")
	}
	if n, _ := imageStats(t, bad); n != 1 {
		t.Errorf("bad track images = %d, want 1", n)
	}
	if n, _ := imageStats(t, good); n != 1 {
		t.Errorf("good track images = %d, want 1", n)
	}
	out := logs.String()
	for _, want := range []string{"invalid image", "albums=1 existing_sidecar=0 extracted=0 tracks=0 compacted=0 images=0 image_bytes=0 reclaimed_bytes=0 skipped=0 errors=1"} {
		if !strings.Contains(out, want) {
			t.Errorf("logs missing %q:\n%s", want, out)
		}
	}

	// Dry run reports the same problem without touching anything.
	logs.Reset()
	if err := cmdStripEmbedded(ctx, a, nil); err == nil {
		t.Fatal("dry run succeeded with invalid embedded image")
	}
	if _, err := os.Stat(filepath.Join(root, "Artist/Album Bad/cover.jpg")); !os.IsNotExist(err) {
		t.Fatal("dry run created cover")
	}
	if !bytes.Equal(beforeBad, readFileBytes(t, bad)) || !bytes.Equal(beforeGood, readFileBytes(t, good)) {
		t.Fatal("dry run modified audio")
	}
}

func TestStripEmbeddedQueryFiltering(t *testing.T) {
	root := t.TempDir()
	example := testlib.Track(t, root, "Artist/Example Album/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Example Album", "TITLE": "One"})
	other := testlib.Track(t, root, "Artist/Other Album/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Other Album", "TITLE": "One"})
	embedImages(t, example, img(t, 600, 600, false))
	embedImages(t, other, img(t, 600, 600, false))

	a := newApp(t, root)
	ctx := context.Background()
	if err := cmdScan(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	beforeOther := readFileBytes(t, other)
	if err := cmdStripEmbedded(ctx, a, []string{"album:Example", "--apply"}); err != nil {
		t.Fatalf("apply with query: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "Artist/Example Album/cover.jpg")); err != nil {
		t.Errorf("matching album missing cover: %v", err)
	}
	if n, _ := imageStats(t, example); n != 0 {
		t.Errorf("matching album images = %d, want 0", n)
	}
	if _, err := os.Stat(filepath.Join(root, "Artist/Other Album/cover.jpg")); !os.IsNotExist(err) {
		t.Errorf("non-matching album got cover: %v", err)
	}
	if n, _ := imageStats(t, other); n != 1 {
		t.Errorf("non-matching album images = %d, want 1", n)
	}
	if !bytes.Equal(beforeOther, readFileBytes(t, other)) {
		t.Error("non-matching album was modified")
	}
}

func TestStripEmbeddedMultipleImages(t *testing.T) {
	root := t.TempDir()
	flac := testlib.Track(t, root, "Artist/Album Multi/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Album Multi", "TITLE": "One"})
	mp3 := testlib.Track(t, root, "Artist/Album Multi/02.mp3",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Album Multi", "TITLE": "Two"})
	embedImages(t, flac, img(t, 800, 800, true), img(t, 400, 400, false))
	embedImages(t, mp3, img(t, 600, 600, false), img(t, 350, 350, true))

	a := newApp(t, root)
	a.cfg.Art.MaxWidth = 400
	ctx := context.Background()
	if err := cmdScan(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	flacTags := readAudioTags(t, flac)
	mp3Tags := readAudioTags(t, mp3)
	_, flacBytes := imageStats(t, flac)
	_, mp3Bytes := imageStats(t, mp3)

	logs := captureLogs(t)
	if err := cmdStripEmbedded(ctx, a, []string{"--apply"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if n, _ := imageStats(t, flac); n != 0 {
		t.Errorf("flac images after apply = %d, want 0", n)
	}
	if n, _ := imageStats(t, mp3); n != 0 {
		t.Errorf("mp3 images after apply = %d, want 0", n)
	}
	if !reflect.DeepEqual(flacTags, readAudioTags(t, flac)) || !reflect.DeepEqual(mp3Tags, readAudioTags(t, mp3)) {
		t.Error("tags changed while clearing multiple images")
	}
	coverBytes := readFileBytes(t, filepath.Join(root, "Artist/Album Multi/cover.jpg"))
	cfg, format, err := image.DecodeConfig(bytes.NewReader(coverBytes))
	if err != nil || format != "jpeg" || cfg.Width != 400 || cfg.Height != 400 {
		t.Errorf("cover = %s %dx%d err=%v; want jpeg 400x400", format, cfg.Width, cfg.Height, err)
	}
	want := fmt.Sprintf("existing_sidecar=0 extracted=1 tracks=2 compacted=0 images=4 image_bytes=%d reclaimed_bytes=", flacBytes+mp3Bytes)
	out := logs.String()
	if !strings.Contains(out, want) || !strings.Contains(out, "skipped=0 errors=0") {
		t.Errorf("logs missing %q:\n%s", want, out)
	}
}

func TestStripEmbeddedSkipsAlbumsWithoutArt(t *testing.T) {
	root := t.TempDir()
	plain := testlib.Track(t, root, "Artist/Plain/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Plain", "TITLE": "One"})
	withSidecar := testlib.Track(t, root, "Artist/With Sidecar/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "With Sidecar", "TITLE": "One"})
	sidecar := filepath.Join(root, "Artist/With Sidecar/cover.jpg")
	existing := img(t, 350, 350, false)
	if err := os.WriteFile(sidecar, existing, 0o644); err != nil {
		t.Fatal(err)
	}

	a := newApp(t, root)
	ctx := context.Background()
	if err := cmdScan(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	beforePlain := readFileBytes(t, plain)
	logs := captureLogs(t)
	if err := cmdStripEmbedded(ctx, a, []string{"--apply"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "Artist/Plain/cover.jpg")); !os.IsNotExist(err) {
		t.Errorf("plain album got a cover: %v", err)
	}
	if !bytes.Equal(beforePlain, readFileBytes(t, plain)) {
		t.Error("plain album file was modified")
	}
	if !bytes.Equal(existing, readFileBytes(t, sidecar)) {
		t.Error("sidecar was modified")
	}
	if n, _ := imageStats(t, withSidecar); n != 0 {
		t.Errorf("sidecar album images = %d, want 0", n)
	}
	out := logs.String()
	if !strings.Contains(out, "albums=2 existing_sidecar=0 extracted=0 tracks=0 compacted=0 images=0 image_bytes=0 reclaimed_bytes=0 skipped=2 errors=0") {
		t.Errorf("logs:\n%s", out)
	}
}

func TestStripEmbeddedWriteFailureBlocksAlbum(t *testing.T) {
	root := t.TempDir()
	track := testlib.Track(t, root, "Artist/Album Conflict/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Album Conflict", "TITLE": "One"})
	embedImages(t, track, img(t, 600, 600, false))
	// A directory at the sidecar path is not a sidecar, and WriteNew reports ErrExists.
	if err := os.Mkdir(filepath.Join(root, "Artist/Album Conflict/cover.jpg"), 0o755); err != nil {
		t.Fatal(err)
	}

	a := newApp(t, root)
	ctx := context.Background()
	if err := cmdScan(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	before := readFileBytes(t, track)
	if err := cmdStripEmbedded(ctx, a, []string{"--apply"}); err == nil {
		t.Fatal("apply succeeded despite non-sidecar path conflict")
	}
	if !bytes.Equal(before, readFileBytes(t, track)) {
		t.Fatal("write conflict stripped audio file")
	}
	if n, _ := imageStats(t, track); n != 1 {
		t.Errorf("images = %d, want 1", n)
	}
}

func TestStripEmbeddedContinuesAfterAlbumError(t *testing.T) {
	root := t.TempDir()
	bad := testlib.Track(t, root, "Artist/Bad/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Bad", "TITLE": "One"})
	good := testlib.Track(t, root, "Artist/Good/01.mp3",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Good", "TITLE": "One"})
	embedImages(t, bad, img(t, 100, 100, false))
	embedImages(t, good, img(t, 600, 600, false))

	a := newApp(t, root)
	ctx := context.Background()
	if err := cmdScan(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	logs := captureLogs(t)
	if err := cmdStripEmbedded(ctx, a, []string{"--apply"}); err == nil {
		t.Fatal("apply did not report album error")
	}
	if _, err := os.Stat(filepath.Join(root, "Artist/Bad/cover.jpg")); !os.IsNotExist(err) {
		t.Error("bad album got a cover")
	}
	if n, _ := imageStats(t, bad); n != 1 {
		t.Errorf("bad album images = %d, want 1", n)
	}
	if _, err := os.Stat(filepath.Join(root, "Artist/Good/cover.jpg")); err != nil {
		t.Errorf("good album missing cover: %v", err)
	}
	if n, _ := imageStats(t, good); n != 0 {
		t.Errorf("good album images = %d, want 0", n)
	}
	out := logs.String()
	if !strings.Contains(out, "albums=2 existing_sidecar=0 extracted=1 tracks=1 compacted=0 images=1") || !strings.Contains(out, "errors=1") {
		t.Errorf("logs:\n%s", out)
	}
}

func TestStripEmbeddedCompactPadding(t *testing.T) {
	root := t.TempDir()
	flac := testlib.Track(t, root, "Artist/Padded Album/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Padded Album", "TITLE": "One"})
	mp3 := testlib.Track(t, root, "Artist/Padded Album/02.mp3",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Padded Album", "TITLE": "Two"})
	// Simulate TagLib's padding left behind after it stripped embedded art.
	for _, p := range []string{flac, mp3} {
		if err := taglib.WriteImage(p, img(t, 600, 600, false)); err != nil {
			t.Fatal(err)
		}
		if err := taglib.WriteImage(p, nil); err != nil {
			t.Fatal(err)
		}
	}
	sidecar := filepath.Join(root, "Artist/Padded Album/cover.jpg")
	existing := img(t, 350, 350, false)
	if err := os.WriteFile(sidecar, existing, 0o644); err != nil {
		t.Fatal(err)
	}
	noSidecar := testlib.Track(t, root, "Artist/No Sidecar/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "No Sidecar", "TITLE": "One"})
	if err := taglib.WriteImage(noSidecar, img(t, 600, 600, false)); err != nil {
		t.Fatal(err)
	}
	if err := taglib.WriteImage(noSidecar, nil); err != nil {
		t.Fatal(err)
	}

	a := newApp(t, root)
	ctx := context.Background()
	if err := cmdScan(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	beforeFlac := readFileBytes(t, flac)
	beforeMP3 := readFileBytes(t, mp3)
	beforeNoSidecar := readFileBytes(t, noSidecar)
	flacTags := readAudioTags(t, flac)
	mp3Tags := readAudioTags(t, mp3)

	// Normal strip without the flag ignores tracks that have no embedded images.
	if err := cmdStripEmbedded(ctx, a, []string{"--apply"}); err != nil {
		t.Fatalf("normal apply: %v", err)
	}
	if !bytes.Equal(beforeFlac, readFileBytes(t, flac)) || !bytes.Equal(beforeMP3, readFileBytes(t, mp3)) ||
		!bytes.Equal(beforeNoSidecar, readFileBytes(t, noSidecar)) {
		t.Fatal("normal apply modified padding-only files")
	}

	// Dry-run compacts padding only and writes nothing.
	logs := captureLogs(t)
	if err := cmdStripEmbedded(ctx, a, []string{"--compact-padding"}); err != nil {
		t.Fatalf("compact dry run: %v", err)
	}
	if !bytes.Equal(beforeFlac, readFileBytes(t, flac)) || !bytes.Equal(beforeMP3, readFileBytes(t, mp3)) ||
		!bytes.Equal(beforeNoSidecar, readFileBytes(t, noSidecar)) {
		t.Fatal("compact dry run modified files")
	}
	out := logs.String()
	if !strings.Contains(out, "strip-embedded would compact") || !strings.Contains(out, "dry_run=true") ||
		!strings.Contains(out, "compact_padding=true") {
		t.Errorf("compact dry-run logs:\n%s", out)
	}
	if !strings.Contains(out, "albums=2 existing_sidecar=1 extracted=0 tracks=0 compacted=") ||
		!strings.Contains(out, "skipped=1 errors=0") {
		t.Errorf("compact dry-run summary:\n%s", out)
	}
	predicted := loggedReclaimed(t, out)
	if predicted <= 0 {
		t.Fatalf("compact dry run predicted %d reclaimed bytes", predicted)
	}

	logs.Reset()
	if err := cmdStripEmbedded(ctx, a, []string{"--compact-padding", "--apply"}); err != nil {
		t.Fatalf("compact apply: %v", err)
	}
	actual := int64(len(beforeFlac) - len(readFileBytes(t, flac)) + len(beforeMP3) - len(readFileBytes(t, mp3)))
	if actual != predicted {
		t.Errorf("compact apply reclaimed %d bytes, dry run predicted %d", actual, predicted)
	}
	if len(readFileBytes(t, flac)) >= len(beforeFlac) {
		t.Errorf("flac did not shrink: %d -> %d", len(beforeFlac), len(readFileBytes(t, flac)))
	}
	if len(readFileBytes(t, mp3)) >= len(beforeMP3) {
		t.Errorf("mp3 did not shrink: %d -> %d", len(beforeMP3), len(readFileBytes(t, mp3)))
	}
	if !bytes.Equal(beforeNoSidecar, readFileBytes(t, noSidecar)) {
		t.Error("album without sidecar was modified by --compact-padding")
	}
	if !bytes.Equal(existing, readFileBytes(t, sidecar)) {
		t.Error("sidecar was modified")
	}
	if !reflect.DeepEqual(flacTags, readAudioTags(t, flac)) || !reflect.DeepEqual(mp3Tags, readAudioTags(t, mp3)) {
		t.Error("tags changed during padding compaction")
	}
	items, _, err := a.load()
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Path == "Artist/Padded Album/01.flac" || it.Path == "Artist/Padded Album/02.mp3" {
			p := filepath.Join(root, filepath.FromSlash(it.Path))
			info, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			if it.Mtime != info.ModTime().UnixNano() || it.Size != info.Size() || it.Images != 0 {
				t.Errorf("index after compact %s = mtime=%d size=%d images=%d; disk mtime=%d size=%d",
					it.Path, it.Mtime, it.Size, it.Images, info.ModTime().UnixNano(), info.Size())
			}
		}
	}
	out = logs.String()
	if !strings.Contains(out, "strip-embedded compacted") || !strings.Contains(out, "compacted=2") ||
		!strings.Contains(out, fmt.Sprintf("reclaimed_bytes=%d", actual)) {
		t.Errorf("compact apply logs:\n%s", out)
	}

	// A second dry run is idempotent.
	logs.Reset()
	if err := cmdStripEmbedded(ctx, a, []string{"--compact-padding"}); err != nil {
		t.Fatalf("idempotent compact dry run: %v", err)
	}
	if !strings.Contains(logs.String(), "compacted=0") || !strings.Contains(logs.String(), "reclaimed_bytes=0") {
		t.Errorf("idempotent compact dry run logs:\n%s", logs.String())
	}
}

func TestStripEmbeddedM4AFlow(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "Artist/Example Album")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	track := filepath.Join(dir, "01.m4a")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi",
		"-i", "sine=frequency=440:sample_rate=44100:duration=0.3",
		"-c:a", "aac", "-b:a", "64k", track).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}
	if err := taglib.WriteTags(track, map[string][]string{
		"ARTIST": {"Artist"}, "ALBUM": {"Example Album"}, "TITLE": {"One"},
	}, taglib.Clear); err != nil {
		t.Fatal(err)
	}
	embedImages(t, track, img(t, 600, 600, false))

	a := newApp(t, root)
	a.cfg.Art.MaxWidth = 400
	ctx := context.Background()
	if err := cmdScan(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	before := readFileBytes(t, track)
	tags := readAudioTags(t, track)

	logs := captureLogs(t)
	if err := cmdStripEmbedded(ctx, a, nil); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	predicted := loggedReclaimed(t, logs.String())
	logs.Reset()
	if err := cmdStripEmbedded(ctx, a, []string{"--apply"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	after := readFileBytes(t, track)
	if len(after) >= len(before) {
		t.Fatalf("M4A did not shrink: %d -> %d", len(before), len(after))
	}
	if int64(len(before)-len(after)) != predicted {
		t.Errorf("M4A reclaimed %d bytes, dry run predicted %d", len(before)-len(after), predicted)
	}
	if n, _ := imageStats(t, track); n != 0 {
		t.Errorf("M4A images after apply = %d, want 0", n)
	}
	if !reflect.DeepEqual(tags, readAudioTags(t, track)) {
		t.Error("M4A tags changed")
	}
	cover := filepath.Join(dir, "cover.jpg")
	coverBytes := readFileBytes(t, cover)
	cfg, format, err := image.DecodeConfig(bytes.NewReader(coverBytes))
	if err != nil || format != "jpeg" || cfg.Width != 400 || cfg.Height != 400 {
		t.Errorf("cover = %s %dx%d err=%v; want jpeg 400x400", format, cfg.Width, cfg.Height, err)
	}
	if n, _ := imageStats(t, track); n != 0 {
		t.Errorf("M4A images after apply = %d, want 0", n)
	}
}
