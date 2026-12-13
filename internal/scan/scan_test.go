package scan

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nizarcan/sleeve/internal/config"
	"github.com/nizarcan/sleeve/internal/library"
	"github.com/nizarcan/sleeve/internal/testlib"
)

func setup(t *testing.T) (*config.Config, *library.DB) {
	t.Helper()
	cfg := config.Default()
	cfg.Directory = t.TempDir()
	cfg.Library = filepath.Join(t.TempDir(), "sleeve.db")
	cfg.Workers = 2
	db, err := library.Open(cfg.Library)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return cfg, db
}

func TestIncrementalFullAndPrune(t *testing.T) {
	t.Parallel()
	cfg, db := setup(t)
	root := cfg.Directory
	p1 := testlib.Track(t, root, "A/Album/01.flac", map[string]string{"ARTIST": "A", "TITLE": "One"})
	testlib.Track(t, root, "A/Album/02.mp3", map[string]string{"ARTIST": "A", "TITLE": "Two"})
	os.WriteFile(filepath.Join(root, "A/Album/bad.flac"), []byte("corrupt"), 0o644)
	os.MkdirAll(filepath.Join(root, ".hidden"), 0o755)
	os.WriteFile(filepath.Join(root, ".hidden/skip.flac"), []byte("x"), 0o644)

	ctx := context.Background()
	res, err := Run(ctx, cfg, db, Options{})
	if err != nil {
		t.Fatalf("initial scan: %v", err)
	}
	if res.Files != 3 || res.New != 3 || res.Errors != 1 || res.Unchanged != 0 {
		t.Fatalf("initial result = %+v", res)
	}

	// Second scan is a no-op.
	res, err = Run(ctx, cfg, db, Options{})
	if err != nil || res.Unchanged != 3 || res.New != 0 || res.Updated != 0 {
		t.Fatalf("second scan = %+v, %v", res, err)
	}

	// --full re-reads unchanged files.
	res, err = Run(ctx, cfg, db, Options{Full: true})
	if err != nil || res.Updated != 3 || res.Unchanged != 0 {
		t.Fatalf("full scan = %+v, %v", res, err)
	}

	// Delete one file and confirm pruning.
	os.Remove(p1)
	res, err = Run(ctx, cfg, db, Options{})
	if err != nil || res.Removed != 1 || res.Files != 2 {
		t.Fatalf("after remove = %+v, %v", res, err)
	}
}

func TestPruneMaxRatioGuardAndForcePrune(t *testing.T) {
	t.Parallel()
	cfg, db := setup(t)
	root := cfg.Directory
	var paths []string
	for i := range 22 {
		p := testlib.Track(t, root, fmt.Sprintf("A/Album/%02d.mp3", i+1), map[string]string{"TITLE": fmt.Sprintf("T%d", i+1)})
		paths = append(paths, p)
	}
	ctx := context.Background()
	if _, err := Run(ctx, cfg, db, Options{}); err != nil {
		t.Fatal(err)
	}
	// Remove 15 of 22 (> 50% prune_max_ratio).
	for _, p := range paths[:15] {
		os.Remove(p)
	}
	if _, err := Run(ctx, cfg, db, Options{}); err == nil || !strings.Contains(err.Error(), "force-prune") {
		t.Fatalf("expected prune guard error, got %v", err)
	}
	res, err := Run(ctx, cfg, db, Options{ForcePrune: true})
	if err != nil || res.Removed != 15 {
		t.Fatalf("force-prune = %+v, %v", res, err)
	}
}

func TestSymlinkAndMissingRoot(t *testing.T) {
	t.Parallel()
	cfg, db := setup(t)
	outside := t.TempDir()
	real := testlib.Track(t, outside, "ext.flac", map[string]string{"TITLE": "Linked"})
	os.MkdirAll(filepath.Join(cfg.Directory, "Links"), 0o755)
	if err := os.Symlink(real, filepath.Join(cfg.Directory, "Links/ext.flac")); err != nil {
		t.Skip("symlinks unavailable")
	}

	res, err := Run(context.Background(), cfg, db, Options{})
	if err != nil || res.New != 1 {
		t.Fatalf("symlink scan = %+v, %v", res, err)
	}

	cfg.Directory = filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := Run(context.Background(), cfg, db, Options{}); err == nil {
		t.Fatal("missing root did not error")
	}
}
