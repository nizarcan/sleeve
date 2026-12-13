package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteNew(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "cover.jpg")

	if err := WriteNew(p, []byte("first"), 0o644); err != nil {
		t.Fatalf("WriteNew: %v", err)
	}
	if err := WriteNew(p, []byte("second"), 0o644); !errors.Is(err, ErrExists) {
		t.Fatalf("second WriteNew = %v, want ErrExists", err)
	}
	got, err := os.ReadFile(p)
	if err != nil || string(got) != "first" {
		t.Fatalf("content = %q, %v; want first", got, err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("leftover temp files: %d", len(entries))
	}
}

func TestWriteExclFallback(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "track.lrc")

	if err := writeExcl(p, []byte("lyrics"), 0o644); err != nil {
		t.Fatalf("writeExcl: %v", err)
	}
	if err := writeExcl(p, []byte("other"), 0o644); !errors.Is(err, ErrExists) {
		t.Fatalf("second writeExcl = %v, want ErrExists", err)
	}
	got, _ := os.ReadFile(p)
	if string(got) != "lyrics" {
		t.Fatalf("content = %q, want lyrics", got)
	}
}

func TestWriteReplace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "track.lrc")

	if err := WriteNew(p, []byte("plain"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteReplace(p, []byte("[00:01.00] synced"), 0o644); err != nil {
		t.Fatalf("WriteReplace: %v", err)
	}
	got, _ := os.ReadFile(p)
	if string(got) != "[00:01.00] synced" {
		t.Fatalf("content = %q", got)
	}
}

func TestMoveFileAndCopyAndRemove(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src := filepath.Join(dir, "src", "file.flac")
	dst := filepath.Join(dir, "dst", "nested", "file.flac")
	os.MkdirAll(filepath.Dir(src), 0o755)
	os.WriteFile(src, []byte("audio"), 0o640)

	if err := MoveFile(src, dst); err != nil {
		t.Fatalf("MoveFile: %v", err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatal("src still exists")
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "audio" {
		t.Fatalf("dst = %q, %v", got, err)
	}

	// Test the EXDEV fallback path directly.
	dst2 := filepath.Join(dir, "dst2", "file.flac")
	os.MkdirAll(filepath.Dir(dst2), 0o755)
	if err := copyAndRemove(dst, dst2); err != nil {
		t.Fatalf("copyAndRemove: %v", err)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("original still exists after copyAndRemove")
	}
	got, err = os.ReadFile(dst2)
	if err != nil || string(got) != "audio" {
		t.Fatalf("dst2 = %q, %v", got, err)
	}
}
