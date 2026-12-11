package tidy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

type Rename struct{ From, To string }

type LeanPlan struct {
	Delete  []string
	Renames []Rename
	Rips    []string // folders holding an unsplit single-file rip, skipped
	Albums  int
	NoCover []string
	Busy    []string // album folders still being written, skipped
}

func (l *LeanPlan) Summary() string {
	byExt := map[string]int{}
	for _, f := range l.Delete {
		e := ext(f)
		if e == "" {
			e = "(none)"
		}
		byExt[e]++
	}
	keys := sortedKeys(byExt)
	sort.SliceStable(keys, func(i, j int) bool { return byExt[keys[i]] > byExt[keys[j]] })
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, byExt[k]))
	}
	return fmt.Sprintf("delete=%d (%s) cover_renames=%d albums=%d without_cover=%d unsplit_rips=%d busy=%d",
		len(l.Delete), strings.Join(parts, " "), len(l.Renames), l.Albums, len(l.NoCover), len(l.Rips), len(l.Busy))
}

// Cover names in media-server priority order (cover.*, folder.*, front.*).
var coverRank = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^cover\.`), regexp.MustCompile(`(?i)^folder\.`), regexp.MustCompile(`(?i)^front\.`),
	regexp.MustCompile(`(?i)^front[ _-]?cover\.`), regexp.MustCompile(`(?i)cover`), regexp.MustCompile(`(?i)front`),
}

// CoverRank orders cover-like image names; -1 means not a cover.
func CoverRank(name string) int {
	for i, re := range coverRank {
		if re.MatchString(name) {
			return i
		}
	}
	return -1
}

var cueTrack = regexp.MustCompile(`(?m)^\s*TRACK\s`)

type file struct {
	rel   string
	size  int64
	mtime time.Time
}

// File is a library file with its size and modification time.
type File struct {
	Rel   string
	Size  int64
	Mtime time.Time
}

// Snapshot is one walk of the library: its files, plus the folders that
// changed within the settle window and are therefore still being written.
type Snapshot struct {
	files []file
	busy  []string
}

// Take walks root, skipping hidden entries and names matching ignore globs.
// A folder is busy when it or a file directly in it changed within settle.
// Folders whose modification time equals ours (recorded after our own moves
// and deletions) are not counted.
func Take(root string, ignore []string, settle time.Duration, ours map[string]time.Time) (*Snapshot, error) {
	s := &Snapshot{}
	cutoff := time.Now().Add(-settle)
	busy := map[string]bool{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == root {
			return err
		}
		name := d.Name()
		skip := strings.HasPrefix(name, ".")
		for _, g := range ignore {
			if ok, _ := path.Match(g, name); ok {
				skip = true
			}
		}
		if skip {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		recent := settle > 0 && info.ModTime().After(cutoff)
		switch {
		case d.IsDir():
			if t, ok := ours[rel]; recent && !(ok && t.Equal(info.ModTime())) {
				busy[rel] = true
			}
		case d.Type().IsRegular():
			s.files = append(s.files, file{rel, info.Size(), info.ModTime()})
			if recent {
				busy[path.Dir(rel)] = true
			}
		}
		return nil
	})
	sort.Slice(s.files, func(i, j int) bool { return s.files[i].rel < s.files[j].rel })
	s.busy = sortedKeys(busy)
	return s, err
}

// Busy reports whether dir or anything below it is still changing.
func (s *Snapshot) Busy(dir string) bool {
	for _, b := range s.busy {
		if dir == "." || b == dir || strings.HasPrefix(b, dir+"/") {
			return true
		}
	}
	return false
}

// Touched lists the folders a plan's moves change, with their parents.
func (p *Plan) Touched() []string {
	var dirs []string
	for _, r := range p.Releases {
		for _, m := range r.Moves {
			dirs = append(dirs, path.Dir(m.Src), path.Dir(m.Dst))
		}
	}
	return withParents(dirs)
}

// Touched lists the folders lean changes, with their parents.
func (l *LeanPlan) Touched() []string {
	var dirs []string
	for _, f := range l.Delete {
		dirs = append(dirs, path.Dir(f))
	}
	for _, r := range l.Renames {
		dirs = append(dirs, path.Dir(r.From))
	}
	return withParents(dirs)
}

func withParents(dirs []string) []string {
	seen := map[string]bool{}
	for _, d := range dirs {
		for ; d != "." && d != "/" && d != "" && !seen[d]; d = path.Dir(d) {
			seen[d] = true
		}
	}
	return sortedKeys(seen)
}

// Allow clears busy marks caused by our own moves: the given folders, their
// subfolders and their parents.
func (s *Snapshot) Allow(dirs []string) {
	kept := s.busy[:0]
	for _, b := range s.busy {
		mine := false
		for _, d := range dirs {
			if b == d || strings.HasPrefix(b, d+"/") || strings.HasPrefix(d, b+"/") || b == "." {
				mine = true
				break
			}
		}
		if !mine {
			kept = append(kept, b)
		}
	}
	s.busy = kept
}

// Paths lists the files, relative and slash-separated.
func (s *Snapshot) Paths() []string {
	out := make([]string, len(s.files))
	for i, f := range s.files {
		out[i] = f.rel
	}
	return out
}

// Files lists the files with size and modification time.
func (s *Snapshot) Files() []File {
	out := make([]File, len(s.files))
	for i, f := range s.files {
		out[i] = File{f.rel, f.size, f.mtime}
	}
	return out
}

// Settled drops releases whose source or destination is still changing and
// returns how many were held back.
func (p *Plan) Settled(s *Snapshot) (*Plan, int) {
	out := &Plan{Notes: p.Notes}
	waiting := 0
	for _, r := range p.Releases {
		if s.Busy(r.Source) || s.Busy(r.Dest) {
			waiting++
			continue
		}
		out.Releases = append(out.Releases, r)
	}
	return out, waiting
}

// PlanLean keeps audio, .lrc files matching a track, and one cover per album
// folder (renamed to cover.<ext>); everything else is deleted. keep globs
// (matched against the relative path and the base name) protect files.
// Albums still being written (busy in the snapshot) are left alone.
func PlanLean(root string, snap *Snapshot, keep []string) *LeanPlan {
	files := snap.files
	lp := &LeanPlan{}

	nAudio := map[string]int{}
	for _, f := range files {
		if audioExt[ext(f.rel)] {
			nAudio[path.Dir(f.rel)]++
		}
	}
	rips := map[string]bool{}
	for _, f := range files {
		if ext(f.rel) != ".cue" || nAudio[path.Dir(f.rel)] == 0 {
			continue
		}
		data, err := os.ReadFile(abs(root, f.rel))
		if err == nil && len(cueTrack.FindAll(bytes.ToUpper(data), -1)) > nAudio[path.Dir(f.rel)] {
			rips[path.Dir(f.rel)] = true
		}
	}
	lp.Rips = sortedKeys(rips)
	inRip := func(rel string) bool {
		for r := range rips {
			if rel == r || strings.HasPrefix(rel, r+"/") {
				return true
			}
		}
		return false
	}
	var live []file
	for _, f := range files {
		if !inRip(f.rel) {
			live = append(live, f)
		}
	}

	stems := map[string]map[string]bool{} // album dir -> audio stems
	for _, f := range live {
		if audioExt[ext(f.rel)] {
			d := path.Dir(f.rel)
			if stems[d] == nil {
				stems[d] = map[string]bool{}
			}
			stems[d][strings.TrimSuffix(path.Base(f.rel), path.Ext(f.rel))] = true
		}
	}
	lp.Albums = len(stems)
	// A file belongs to its nearest album folder; files outside any album
	// to their own folder. Busy units are left for a later run.
	unit := func(rel string) string {
		d := path.Dir(rel)
		for x := d; ; x = path.Dir(x) {
			if stems[x] != nil {
				return x
			}
			if x == "." {
				return d
			}
		}
	}

	covers := map[string]bool{}
	for _, album := range sortedKeys(stems) {
		if snap.Busy(album) {
			lp.Busy = append(lp.Busy, album)
			continue
		}
		type cand struct {
			sub, notCoverJPG bool
			rank             int
			size             int64
			rel              string
		}
		var cs []cand
		for _, f := range live {
			if !imageExt[ext(f.rel)] {
				continue
			}
			d := path.Dir(f.rel)
			inAlbum := d == album || album == "." && d != "." && stems[d] == nil ||
				album != "." && strings.HasPrefix(f.rel, album+"/") && stems[d] == nil
			if !inAlbum {
				continue
			}
			if r := CoverRank(path.Base(f.rel)); r >= 0 {
				cs = append(cs, cand{d != album, path.Base(f.rel) != "cover.jpg", r, f.size, f.rel})
			}
		}
		if len(cs) == 0 {
			lp.NoCover = append(lp.NoCover, album)
			continue
		}
		sort.Slice(cs, func(i, j int) bool {
			a, b := cs[i], cs[j]
			if a.sub != b.sub {
				return !a.sub
			}
			if a.rank != b.rank {
				return a.rank < b.rank
			}
			if a.notCoverJPG != b.notCoverJPG {
				return !a.notCoverJPG
			}
			if a.size != b.size {
				return a.size > b.size
			}
			return a.rel < b.rel
		})
		best := cs[0].rel
		covers[best] = true
		if target := path.Join(album, "cover"+ext(best)); target != best {
			lp.Renames = append(lp.Renames, Rename{best, target})
		}
	}

	kept := func(rel string) bool {
		for _, g := range keep {
			if ok, _ := path.Match(g, rel); ok {
				return true
			}
			if ok, _ := path.Match(g, path.Base(rel)); ok {
				return true
			}
		}
		return false
	}
	for _, f := range live {
		d := path.Dir(f.rel)
		e := ext(f.rel)
		if snap.Busy(unit(f.rel)) {
			continue
		}
		switch {
		case audioExt[e], covers[f.rel], kept(f.rel):
		case e == ".lrc" && stems[d][strings.TrimSuffix(path.Base(f.rel), path.Ext(f.rel))]:
		default:
			lp.Delete = append(lp.Delete, f.rel)
		}
	}
	return lp
}

// ApplyLean deletes, renames covers into place and prunes empty folders.
// Cover renames are appended to undo when it is not nil.
func ApplyLean(root string, lp *LeanPlan, undo io.Writer) error {
	dirs := map[string]bool{}
	for _, f := range lp.Delete {
		if err := os.Remove(abs(root, f)); err != nil && !os.IsNotExist(err) {
			return err
		}
		dirs[path.Dir(f)] = true
	}
	for _, r := range lp.Renames {
		// A case variant in the way (Cover.jpg vs cover.jpg) was deleted above.
		if err := rename(root, r.From, r.To); err != nil {
			return err
		}
		if undo != nil {
			if err := json.NewEncoder(undo).Encode(Move{r.From, r.To}); err != nil {
				return err
			}
		}
		dirs[path.Dir(r.From)] = true
	}
	PruneEmpty(root, dirs)
	return nil
}
