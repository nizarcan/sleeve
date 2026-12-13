package tidy

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nizarcan/sleeve/internal/config"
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
	keys := slices.SortedFunc(maps.Keys(byExt), func(a, b string) int {
		if c := cmp.Compare(byExt[b], byExt[a]); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%d", k, byExt[k])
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
		if err != nil {
			slog.Warn("tidy walk", "path", p, "err", err)
			if d != nil && d.IsDir() && p != root {
				return fs.SkipDir
			}
			return nil
		}
		if p == root {
			return nil
		}
		name := d.Name()
		skip := strings.HasPrefix(name, ".")
		if !skip {
			for _, g := range ignore {
				if ok, _ := path.Match(g, name); ok {
					skip = true
					break
				}
			}
		}
		if skip {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		var info fs.FileInfo
		if d.Type()&fs.ModeSymlink != 0 {
			info, err = os.Stat(p)
		} else {
			info, err = d.Info()
		}
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		recent := settle > 0 && info.ModTime().After(cutoff)
		switch {
		case info.IsDir():
			if t, ok := ours[rel]; recent && !(ok && t.Equal(info.ModTime())) {
				busy[rel] = true
			}
		case info.Mode().IsRegular():
			s.files = append(s.files, file{rel, info.Size(), info.ModTime()})
			if recent {
				busy[path.Dir(rel)] = true
			}
		}
		return nil
	})
	slices.SortFunc(s.files, func(a, b file) int { return cmp.Compare(a.rel, b.rel) })
	s.busy = sortedKeys(busy)
	return s, err
}

// Busy reports whether dir or anything below it is still changing, in O(log B).
func (s *Snapshot) Busy(dir string) bool {
	if len(s.busy) == 0 {
		return false
	}
	if dir == "." {
		return true
	}
	if _, ok := slices.BinarySearch(s.busy, dir); ok {
		return true
	}
	prefix := dir + "/"
	i, _ := slices.BinarySearch(s.busy, prefix)
	return i < len(s.busy) && strings.HasPrefix(s.busy[i], prefix)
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

type LeanOptions struct {
	Keep          []string
	AudioExts     map[string]bool // nil uses config.Default().Scan.AudioExtSet()
	CoverFilename string          // empty defaults to "cover.jpg"
}

// PlanLean keeps audio, .lrc files matching a track, and one cover per album
// folder (renamed to cover.<ext>); everything else is deleted.
func PlanLean(root string, snap *Snapshot, keep []string) *LeanPlan {
	return PlanLeanWith(root, snap, LeanOptions{Keep: keep})
}

// UnsplitRips returns folders containing a .cue sheet with more TRACK entries
// than audio files in that folder. Both BuildWith and PlanLeanWith skip these
// so single-file rips are left untouched for sleeve split.
func UnsplitRips(root string, snap *Snapshot, audioExt map[string]bool) map[string]bool {
	if len(audioExt) == 0 {
		audioExt = defaultAudioExt
	}
	files := snap.files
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
	return rips
}

// PlanLeanWith is like PlanLean with explicit audio extensions and target cover filename.
func PlanLeanWith(root string, snap *Snapshot, opt LeanOptions) *LeanPlan {
	audioExt := opt.AudioExts
	if len(audioExt) == 0 {
		audioExt = defaultAudioExt
	}
	coverFilename := opt.CoverFilename
	if coverFilename == "" {
		coverFilename = "cover.jpg"
	}
	coverStem := strings.ToLower(strings.TrimSuffix(coverFilename, path.Ext(coverFilename)))

	files := snap.files
	lp := &LeanPlan{}

	rips := UnsplitRips(root, snap, audioExt)
	lp.Rips = sortedKeys(rips)

	// Walk parent directories instead of scanning all rips for every file (O(depth)).
	inRip := func(rel string) bool {
		if len(rips) == 0 {
			return false
		}
		for d := path.Dir(rel); ; d = path.Dir(d) {
			if rips[d] {
				return true
			}
			if d == "." || d == "/" || d == "" {
				return false
			}
		}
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

	// A file belongs to its nearest enclosing album folder; files outside any
	// album belong to their own folder.
	unit := func(rel string) string {
		d := path.Dir(rel)
		for x := d; ; x = path.Dir(x) {
			if stems[x] != nil {
				return x
			}
			if x == "." || x == "/" || x == "" {
				return d
			}
		}
	}

	// Pre-bucket cover candidates by nearest enclosing album in one O(F * depth)
	// pass (eliminating O(A * F) and preventing parent albums from stealing
	// covers inside nested sub-albums).
	type cand struct {
		sub, notPreferred bool
		rank              int
		size              int64
		rel               string
	}
	candsByAlbum := make(map[string][]cand, len(stems))
	for _, f := range live {
		if !config.IsImageExt(ext(f.rel)) {
			continue
		}
		album := unit(f.rel)
		if stems[album] == nil {
			continue
		}
		base := path.Base(f.rel)
		r := CoverRank(base)
		if r < 0 && strings.EqualFold(strings.TrimSuffix(base, path.Ext(base)), coverStem) {
			r = 0
		}
		if r >= 0 {
			candsByAlbum[album] = append(candsByAlbum[album], cand{
				sub:          path.Dir(f.rel) != album,
				notPreferred: base != coverFilename,
				rank:         r,
				size:         f.size,
				rel:          f.rel,
			})
		}
	}

	covers := map[string]bool{}
	for _, album := range sortedKeys(stems) {
		if snap.Busy(album) {
			lp.Busy = append(lp.Busy, album)
			continue
		}
		cs := candsByAlbum[album]
		if len(cs) == 0 {
			lp.NoCover = append(lp.NoCover, album)
			continue
		}
		slices.SortFunc(cs, func(a, b cand) int {
			if a.sub != b.sub {
				if !a.sub {
					return -1
				}
				return 1
			}
			if c := cmp.Compare(a.rank, b.rank); c != 0 {
				return c
			}
			if a.notPreferred != b.notPreferred {
				if !a.notPreferred {
					return -1
				}
				return 1
			}
			if c := cmp.Compare(b.size, a.size); c != 0 {
				return c
			}
			return cmp.Compare(a.rel, b.rel)
		})
		best := cs[0].rel
		covers[best] = true
		if target := path.Join(album, coverStem+ext(best)); target != best {
			lp.Renames = append(lp.Renames, Rename{best, target})
		}
	}

	kept := func(rel string) bool {
		for _, g := range opt.Keep {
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
		if audioExt[e] || covers[f.rel] {
			continue
		}
		if e == ".lrc" && stems[d][strings.TrimSuffix(path.Base(f.rel), path.Ext(f.rel))] {
			continue
		}
		if kept(f.rel) || snap.Busy(unit(f.rel)) {
			continue
		}
		lp.Delete = append(lp.Delete, f.rel)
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
	var bw *bufio.Writer
	var enc *json.Encoder
	if undo != nil {
		bw = bufio.NewWriter(undo)
		enc = json.NewEncoder(bw)
	}
	for _, r := range lp.Renames {
		// A case variant in the way (Cover.jpg vs cover.jpg) was deleted above.
		if err := rename(root, r.From, r.To); err != nil {
			return err
		}
		if enc != nil {
			if err := enc.Encode(Move{r.From, r.To}); err != nil {
				return err
			}
		}
		dirs[path.Dir(r.From)] = true
	}
	if bw != nil {
		if err := bw.Flush(); err != nil {
			return err
		}
		if f, ok := undo.(interface{ Sync() error }); ok {
			if err := f.Sync(); err != nil {
				return err
			}
		}
	}
	PruneEmpty(root, dirs)
	return nil
}
