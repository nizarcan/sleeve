package tidy

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

func abs(root, rel string) string { return filepath.Join(root, filepath.FromSlash(rel)) }

// Check verifies that every source exists and no destination is taken or
// planned twice. Case-only renames of the same file are allowed.
func Check(root string, p *Plan) error {
	var errs []string
	seen := map[string]bool{}
	for _, r := range p.Releases {
		for _, m := range r.Moves {
			src, dst := abs(root, m.Src), abs(root, m.Dst)
			si, err := os.Lstat(src)
			if err != nil {
				errs = append(errs, "missing source: "+m.Src)
			}
			if di, err := os.Lstat(dst); err == nil && (si == nil || !os.SameFile(si, di)) {
				errs = append(errs, "destination taken: "+m.Dst)
			}
			if seen[strings.ToLower(m.Dst)] {
				errs = append(errs, "destination planned twice: "+m.Dst)
			}
			seen[strings.ToLower(m.Dst)] = true
		}
	}
	if len(errs) > 0 {
		if len(errs) > 20 {
			errs = append(errs[:20], fmt.Sprintf("... and %d more", len(errs)-20))
		}
		return errors.New(strings.Join(errs, "\n"))
	}
	return nil
}

// rename never replaces an existing file; a case-only rename of the same
// file goes through a temporary name for case-insensitive filesystems.
func rename(root, src, dst string) error {
	s, d := abs(root, src), abs(root, dst)
	si, err := os.Lstat(s)
	if err != nil {
		return err
	}
	if di, err := os.Lstat(d); err == nil {
		if !os.SameFile(si, di) {
			return fmt.Errorf("%s: %w", dst, os.ErrExist)
		}
		tmp := d + ".sleeve-case"
		if err := os.Rename(s, tmp); err != nil {
			return err
		}
		return os.Rename(tmp, d)
	}
	if err := os.MkdirAll(filepath.Dir(d), 0o755); err != nil {
		return err
	}
	return os.Rename(s, d)
}

// Apply renames everything in the plan, logging each completed move to undo
// (JSON lines) before the next one, then removes emptied source folders.
// onMove is called after each rename, e.g. to update an index.
func Apply(root string, p *Plan, undo io.Writer, onMove func(Move) error) (int, error) {
	if err := Check(root, p); err != nil {
		return 0, err
	}
	enc := json.NewEncoder(undo)
	n := 0
	dirs := map[string]bool{}
	for _, r := range p.Releases {
		for _, m := range r.Moves {
			if err := rename(root, m.Src, m.Dst); err != nil {
				return n, err
			}
			n++
			if err := enc.Encode(m); err != nil {
				return n, err
			}
			if f, ok := undo.(interface{ Sync() error }); ok {
				f.Sync()
			}
			dirs[path.Dir(m.Src)] = true
			if onMove != nil {
				if err := onMove(m); err != nil {
					return n, err
				}
			}
		}
	}
	PruneEmpty(root, dirs)
	return n, nil
}

// Undo reverses the moves in an undo log, newest first. Entries whose file
// is gone (deleted since) are skipped with a warning.
func Undo(root string, log io.Reader, onMove func(Move) error) (int, error) {
	var moves []Move
	sc := bufio.NewScanner(log)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var m Move
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			return 0, err
		}
		moves = append(moves, m)
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	dirs := map[string]bool{}
	n := 0
	for i := len(moves) - 1; i >= 0; i-- {
		back := Move{Src: moves[i].Dst, Dst: moves[i].Src}
		if _, err := os.Lstat(abs(root, back.Src)); os.IsNotExist(err) {
			slog.Warn("undo: file is gone, skipped", "path", back.Src)
			continue
		}
		if err := rename(root, back.Src, back.Dst); err != nil {
			return n, err
		}
		n++
		dirs[path.Dir(back.Src)] = true
		if onMove != nil {
			if err := onMove(back); err != nil {
				return n, err
			}
		}
	}
	PruneEmpty(root, dirs)
	return n, nil
}

// PruneEmpty removes the given folders and their parents while empty.
func PruneEmpty(root string, dirs map[string]bool) []string {
	list := make([]string, 0, len(dirs))
	for d := range dirs {
		list = append(list, d)
	}
	sort.Slice(list, func(i, j int) bool { return len(list[i]) > len(list[j]) })
	var removed []string
	for _, d := range list {
		for d != "." && d != "/" && d != "" {
			if os.Remove(abs(root, d)) != nil { // fails unless empty
				break
			}
			removed = append(removed, d)
			d = path.Dir(d)
		}
	}
	return removed
}
