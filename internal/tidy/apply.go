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
// planned twice. Destinations that are also sources in the same plan (chains
// or swaps) and case-only renames of the same file are allowed.
func Check(root string, p *Plan) error {
	sources := map[string]bool{}
	for _, r := range p.Releases {
		for _, m := range r.Moves {
			sources[strings.ToLower(m.Src)] = true
		}
	}
	var errs []string
	seen := map[string]bool{}
	for _, r := range p.Releases {
		for _, m := range r.Moves {
			src, dst := abs(root, m.Src), abs(root, m.Dst)
			si, err := os.Lstat(src)
			if err != nil {
				errs = append(errs, "missing source: "+m.Src)
			}
			dl := strings.ToLower(m.Dst)
			if di, err := os.Lstat(dst); err == nil && (si == nil || !os.SameFile(si, di)) && !sources[dl] {
				errs = append(errs, "destination taken: "+m.Dst)
			}
			if seen[dl] {
				errs = append(errs, "destination planned twice: "+m.Dst)
			}
			seen[dl] = true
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
// file goes through a unique temporary name for case-insensitive filesystems.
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
		tmpRel, err := tempRel(root, dst)
		if err != nil {
			return err
		}
		tmp := abs(root, tmpRel)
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

// tempRel allocates a unique unused relative path in the same directory as rel.
func tempRel(root, rel string) (string, error) {
	dir := path.Dir(rel)
	base := path.Base(rel)
	absDir := abs(root, dir)
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(absDir, "."+base+".sleeve-tmp-*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	return path.Join(dir, filepath.Base(name)), nil
}

type step struct {
	move   Move
	counts bool // true for logical moves, false for internal temp hops
}

// orderMoves schedules moves topologically so chains (a->b, b->c) execute
// without colliding, and breaks cycles / swaps / case-only renames via unique
// temporary paths in the same directory.
func orderMoves(root string, moves []Move) ([]step, error) {
	if len(moves) == 0 {
		return nil, nil
	}
	srcIdx := make(map[string]int, len(moves))
	for i, m := range moves {
		srcIdx[strings.ToLower(m.Src)] = i
	}
	// blockedBy[i] = j means move i's destination is currently held by move j's source,
	// so j must execute before i.
	blockedBy := make([]int, len(moves))
	dependents := make([][]int, len(moves))
	for i, m := range moves {
		if j, ok := srcIdx[strings.ToLower(m.Dst)]; ok {
			blockedBy[i] = j
			dependents[j] = append(dependents[j], i)
		} else {
			blockedBy[i] = -1
		}
	}

	done := make([]bool, len(moves))
	var queue []int
	for i := range moves {
		if blockedBy[i] == -1 {
			queue = append(queue, i)
		}
	}

	var out []step
	for len(queue) > 0 {
		i := queue[0]
		queue = queue[1:]
		if done[i] {
			continue
		}
		done[i] = true
		out = append(out, step{move: moves[i], counts: true})
		for _, dep := range dependents[i] {
			blockedBy[dep] = -1
			queue = append(queue, dep)
		}
	}

	// Any remaining moves participate in cycles (including 1-node case-only renames
	// and k-node swaps). Break each cycle with a single unique temp hop.
	for i := range moves {
		if done[i] {
			continue
		}
		// Walk forward along blockedBy to collect the cycle (a chain leading
		// into a cycle has its tail resolved once the cycle opens).
		seenPos := map[int]int{}
		var pathIdx []int
		cur := i
		for !done[cur] {
			if pos, ok := seenPos[cur]; ok {
				cycle := pathIdx[pos:]
				// cycle[k]'s Dst == cycle[(k+1)%len].Src.
				// Stage cycle[0].Src -> tmp, then run cycle[len-1], ..., cycle[1],
				// then tmp -> cycle[0].Dst.
				first := cycle[0]
				tmp, err := tempRel(root, moves[first].Src)
				if err != nil {
					return nil, err
				}
				out = append(out, step{move: Move{Src: moves[first].Src, Dst: tmp}, counts: false})
				done[first] = true
				for k := len(cycle) - 1; k >= 1; k-- {
					idx := cycle[k]
					out = append(out, step{move: moves[idx], counts: true})
					done[idx] = true
				}
				out = append(out, step{move: Move{Src: tmp, Dst: moves[first].Dst}, counts: true})
				// Release any non-cycle nodes that were waiting on this cycle.
				for _, idx := range cycle {
					for _, dep := range dependents[idx] {
						if !done[dep] {
							blockedBy[dep] = -1
							queue = append(queue, dep)
						}
					}
				}
				for len(queue) > 0 {
					q := queue[0]
					queue = queue[1:]
					if done[q] {
						continue
					}
					done[q] = true
					out = append(out, step{move: moves[q], counts: true})
					for _, dep := range dependents[q] {
						if !done[dep] {
							blockedBy[dep] = -1
							queue = append(queue, dep)
						}
					}
				}
				break
			}
			seenPos[cur] = len(pathIdx)
			pathIdx = append(pathIdx, cur)
			cur = blockedBy[cur]
		}
	}
	return out, nil
}

// Apply renames everything in the plan, logging each completed move to undo
// (JSON lines), then removes emptied source folders.
// onMove is called after each physical rename, e.g. to update an index.
func Apply(root string, p *Plan, undo io.Writer, onMove func(Move) error) (int, error) {
	if err := Check(root, p); err != nil {
		return 0, err
	}
	var all []Move
	for _, r := range p.Releases {
		all = append(all, r.Moves...)
	}
	steps, err := orderMoves(root, all)
	if err != nil {
		return 0, err
	}

	bw := bufio.NewWriter(undo)
	enc := json.NewEncoder(bw)
	syncUndo := func() error {
		if err := bw.Flush(); err != nil {
			return err
		}
		if f, ok := undo.(interface{ Sync() error }); ok {
			return f.Sync()
		}
		return nil
	}

	n := 0
	dirs := map[string]bool{}
	sinceSync := 0
	for _, st := range steps {
		m := st.move
		if err := rename(root, m.Src, m.Dst); err != nil {
			_ = syncUndo()
			return n, err
		}
		if st.counts {
			n++
		}
		if err := enc.Encode(m); err != nil {
			_ = syncUndo()
			return n, err
		}
		sinceSync++
		// Flush & sync periodically (not per-file) so NFS COMMITs stay fast
		// while preserving durability on large batches.
		if sinceSync >= 50 {
			if err := syncUndo(); err != nil {
				return n, err
			}
			sinceSync = 0
		}
		dirs[path.Dir(m.Src)] = true
		if onMove != nil {
			if err := onMove(m); err != nil {
				_ = syncUndo()
				return n, err
			}
		}
	}
	if err := syncUndo(); err != nil {
		return n, err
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
