package testlib

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"go.senan.xyz/taglib"
)

func fixture(ext string) string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "testdata", "silence."+ext)
}

// Track copies a 3-second silent fixture to root/rel and writes tags.
func Track(t testing.TB, root, rel string, tags map[string]string) string {
	t.Helper()
	ext := filepath.Ext(rel)[1:]
	data, err := os.ReadFile(fixture(ext))
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	m := map[string][]string{}
	for k, v := range tags {
		m[k] = []string{v}
	}
	if err := taglib.WriteTags(p, m, taglib.Clear); err != nil {
		t.Fatal(err)
	}
	return p
}
