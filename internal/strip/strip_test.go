package strip

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"go.senan.xyz/taglib"

	"github.com/nizarcan/sleeve/internal/config"
	"github.com/nizarcan/sleeve/internal/library"
	"github.com/nizarcan/sleeve/internal/scan"
	"github.com/nizarcan/sleeve/internal/testlib"
)

func makeJPEG(t *testing.T, w, h int, fill uint8) []byte {
	t.Helper()
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range m.Pix {
		m.Pix[i] = fill
	}
	m.Set(0, 0, color.Black)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, m, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestStripTrackDryRunAndApply(t *testing.T) {
	root := t.TempDir()
	path := testlib.Track(t, root, "A/Album/01.flac",
		map[string]string{"ARTIST": "A", "ALBUM": "Album", "TITLE": "One"})
	img1 := makeJPEG(t, 500, 500, 100)
	img2 := makeJPEG(t, 400, 400, 200)
	if err := taglib.WriteImage(path, img1); err != nil {
		t.Fatal(err)
	}
	if err := taglib.WriteImageOptions(path, img2, 1, "Back Cover", "second", ""); err != nil {
		t.Fatal(err)
	}
	before := readFile(t, path)
	tags := readTags(t, path)
	wantBytes := int64(len(img1) + len(img2))

	out, err := rewriteTrack(path, true, true)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !out.changed || out.images != 2 || out.imageBytes != wantBytes || out.reclaimed <= 0 {
		t.Fatalf("dry run = %+v; want 2 images, %d image bytes, positive reclaimed", out, wantBytes)
	}
	if !bytes.Equal(before, readFile(t, path)) {
		t.Fatal("dry run modified file")
	}

	out2, err := rewriteTrack(path, false, true)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !out2.changed || out2.images != 2 || out2.imageBytes != wantBytes || out2.reclaimed != out.reclaimed {
		t.Fatalf("apply = %+v; want predicted reclaimed %d", out2, out.reclaimed)
	}
	if after := readFile(t, path); len(after) >= len(before) {
		t.Fatalf("apply did not shrink file: %d -> %d", len(before), len(after))
	} else if int64(len(before)-len(after)) != out2.reclaimed {
		t.Fatalf("actual reclaimed %d != reported %d", len(before)-len(after), out2.reclaimed)
	}
	props, err := taglib.ReadProperties(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(props.Images) != 0 {
		t.Fatalf("images remaining = %d", len(props.Images))
	}
	if !reflect.DeepEqual(tags, readTags(t, path)) {
		t.Fatalf("tags changed: %v -> %v", tags, readTags(t, path))
	}

	out3, err := rewriteTrack(path, false, true)
	if err != nil || out3.changed || out3.images != 0 || out3.imageBytes != 0 || out3.reclaimed != 0 {
		t.Fatalf("idempotent apply = %+v, %v", out3, err)
	}
}

func TestRunnerDryRunAndApplyCounts(t *testing.T) {
	cfg := config.Default()
	cfg.Directory = t.TempDir()
	cfg.Library = filepath.Join(t.TempDir(), "sleeve.db")
	cfg.Workers = 2
	db, err := library.Open(cfg.Library)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	root := cfg.Directory
	p1 := testlib.Track(t, root, "Artist/Album/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Album", "TITLE": "One"})
	p2 := testlib.Track(t, root, "Artist/Album/02.mp3",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Album", "TITLE": "Two"})
	for _, p := range []string{p1, p2} {
		if err := taglib.WriteImage(p, makeJPEG(t, 600, 600, 150)); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if _, err := scan.Run(ctx, cfg, db, scan.Options{}); err != nil {
		t.Fatal(err)
	}
	_, albums, err := db.Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	hasSidecar := func(dir string) bool {
		_, err := os.Stat(filepath.Join(dir, "cover.jpg"))
		return err == nil
	}
	r := New(cfg, db, hasSidecar)

	before1 := readFile(t, p1)
	before2 := readFile(t, p2)
	res := r.Run(ctx, albums, Options{DryRun: true})
	if res.Albums != 1 || res.Extracted != 1 || res.Tracks != 2 || res.Images != 2 || res.ImageBytes == 0 || res.Reclaimed == 0 || res.Errors != 0 || res.Skipped != 0 {
		t.Fatalf("dry run result = %+v", res)
	}
	if _, err := os.Stat(filepath.Join(root, "Artist/Album/cover.jpg")); !os.IsNotExist(err) {
		t.Fatal("dry run wrote sidecar")
	}
	if !bytes.Equal(before1, readFile(t, p1)) || !bytes.Equal(before2, readFile(t, p2)) {
		t.Fatal("dry run modified audio")
	}

	beforeSizes := int64(len(before1) + len(before2))
	predicted := res.Reclaimed
	res = r.Run(ctx, albums, Options{})
	if res.Albums != 1 || res.Extracted != 1 || res.Tracks != 2 || res.Images != 2 || res.Reclaimed != predicted || res.Errors != 0 || res.Skipped != 0 {
		t.Fatalf("apply result = %+v (predicted reclaimed %d)", res, predicted)
	}
	afterSizes := int64(len(readFile(t, p1)) + len(readFile(t, p2)))
	if beforeSizes-afterSizes != res.Reclaimed {
		t.Fatalf("actual reclaimed %d != reported %d", beforeSizes-afterSizes, res.Reclaimed)
	}
	if info, err := os.Stat(filepath.Join(root, "Artist/Album/cover.jpg")); err != nil || info.Size() == 0 {
		t.Fatalf("sidecar after apply: %v", err)
	}
	items, _, err := db.Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Images != 0 {
			t.Errorf("index images for %s = %d, want 0", it.Path, it.Images)
		}
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func readTags(t *testing.T, path string) map[string][]string {
	t.Helper()
	tags, err := taglib.ReadTags(path)
	if err != nil {
		t.Fatal(err)
	}
	return tags
}
