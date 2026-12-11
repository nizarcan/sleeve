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
)

type Rename struct{ From, To string }

type LeanPlan struct {
	Delete  []string
	Renames []Rename
	Rips    []string // folders holding an unsplit single-file rip, skipped
	Albums  int
	NoCover []string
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
	return fmt.Sprintf("delete=%d (%s) cover_renames=%d albums=%d without_cover=%d unsplit_rips=%d",
		len(l.Delete), strings.Join(parts, " "), len(l.Renames), l.Albums, len(l.NoCover), len(l.Rips))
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
	rel  string
	size int64
}

// Walk lists library files (relative, slash-separated), skipping hidden
// entries and names matching ignore globs.
func Walk(root string, ignore []string) ([]string, error) {
	fs, err := walk(root, ignore)
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.rel
	}
	return out, err
}

func walk(root string, ignore []string) ([]file, error) {
	var out []file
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
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		out = append(out, file{filepath.ToSlash(rel), info.Size()})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].rel < out[j].rel })
	return out, err
}

// PlanLean keeps audio, .lrc files matching a track, and one cover per album
// folder (renamed to cover.<ext>); everything else is deleted. keep globs
// (matched against the relative path and the base name) protect files.
func PlanLean(root string, ignore, keep []string) (*LeanPlan, error) {
	files, err := walk(root, ignore)
	if err != nil {
		return nil, err
	}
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

	covers := map[string]bool{}
	for _, album := range sortedKeys(stems) {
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
		switch {
		case audioExt[e], covers[f.rel], kept(f.rel):
		case e == ".lrc" && stems[d][strings.TrimSuffix(path.Base(f.rel), path.Ext(f.rel))]:
		default:
			lp.Delete = append(lp.Delete, f.rel)
		}
	}
	return lp, nil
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
