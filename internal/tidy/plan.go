// Package tidy renames a library into
//
//	<Album Artist>/<Album> (<Year>)/[D-]NN - Title.ext
//
// without touching tags, and leans it down to audio, one cover per album and
// matching .lrc lyrics.
package tidy

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/nizarcan/sleeve/internal/config"
	"github.com/nizarcan/sleeve/internal/library"
	"github.com/nizarcan/sleeve/internal/text"
)

type Move struct {
	Src string `json:"src"`
	Dst string `json:"dst"`
}

type Release struct {
	Source string   `json:"source"`
	Dest   string   `json:"dest"`
	Albums []string `json:"albums"`
	Moves  []Move   `json:"moves"`
}

type Note struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
}

type Plan struct {
	Releases []Release `json:"releases"`
	Notes    []Note    `json:"notes"`
}

func (p *Plan) Files() int {
	n := 0
	for _, r := range p.Releases {
		n += len(r.Moves)
	}
	return n
}

var (
	quotes   = strings.NewReplacer("’", "'", "‘", "'", "“", `"`, "”", `"`)
	colonSp  = regexp.MustCompile(`:\s`)
	badChars = regexp.MustCompile(`[<>"|?*\x00-\x1f]`)
	spaces   = regexp.MustCompile(`\s+`)
)

// Clean makes a tag value safe as a file or folder name. Leading dots are
// dropped because media servers skip hidden folders.
func Clean(name string) string {
	const limit = 150
	name = quotes.Replace(name)
	name = colonSp.ReplaceAllString(name, " - ")
	name = strings.NewReplacer(":", "-", "/", "-", `\`, "-").Replace(name)
	name = badChars.ReplaceAllString(name, "")
	name = strings.TrimSpace(spaces.ReplaceAllString(name, " "))
	name = strings.TrimSpace(strings.TrimLeft(strings.TrimRight(name, ". "), "."))
	if len(name) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(name[cut]) {
			cut--
		}
		name = strings.TrimRight(name[:cut], ". ")
	}
	if name == "" {
		return "_"
	}
	return name
}

var (
	defaultAudioExt = config.Default().Scan.AudioExtSet()
	// Files that move with a release; everything else is left for Lean.
	carryExt      = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".cue": true}
	groupRe       = regexp.MustCompile(`[(\[{]([^()\[\]{}]+)[)\]}]`)
	trackPrefixRe = regexp.MustCompile(`^(?:(\d+)-)?(\d+)\s*(?:-\s*|\.\s+)`)
	notEdition    = regexp.MustCompile(`(?i)^(\d{4}([-–, ]+\d{4})?|.*\b(flac|mp3|aac|alac|wav|web|cd|vinyl|lp|hi-?res|mqa|tidal|atmos|e-ac-3|pmedia)\b.*` +
		`|.*\d+\s*(bit|khz)\b.*|\d+([-_/,.]\d+)+|\d{3}|\{.*|[\d\s,-]+|e|m)$`)
)

// stripTrackPrefix removes a single leading track (and optional disc) prefix
// matching the track's own numbers from a fallback filename stem, so reruns
// never repeatedly prepend "NN - " when a track has no TITLE tag.
func stripTrackPrefix(stem string, disc, track int) string {
	m := trackPrefixRe.FindStringSubmatchIndex(stem)
	if m == nil {
		return stem
	}
	if m[2] != -1 {
		d, err := strconv.Atoi(stem[m[2]:m[3]])
		if err != nil || d != max(disc, 1) {
			return stem
		}
	}
	n, err := strconv.Atoi(stem[m[4]:m[5]])
	if err != nil || n != track {
		return stem
	}
	rest := strings.TrimSpace(stem[m[1]:])
	if rest == "" {
		return stem
	}
	return rest
}

func ext(p string) string { return strings.ToLower(path.Ext(p)) }

// AlbumArtist picks the folder artist like Navidrome, falling back to
// "[Unknown Artist]" when no artist tags exist.
func AlbumArtist(it *library.Item) string {
	if a := it.AlbumArtist(); a != "" {
		return a
	}
	return "[Unknown Artist]"
}

// edition keeps bracketed source-folder fragments that name an edition
// ("Deluxe", "Remastered 2011") and drops rip details.
func edition(source, album string) string {
	var keep []string
	lowerAlbum := strings.ToLower(album)
	for _, m := range groupRe.FindAllStringSubmatch(path.Base(source), -1) {
		g := strings.TrimSpace(m[1])
		if !notEdition.MatchString(g) && !strings.Contains(lowerAlbum, strings.ToLower(g)) {
			keep = append(keep, "("+g+")")
		}
	}
	return strings.Join(keep, " ")
}

func formatTag(tracks []*library.Item) string {
	t := tracks[0]
	s := strings.ToUpper(strings.TrimPrefix(ext(t.Path), "."))
	if t.BitDepth > 0 && t.SampleRate > 0 {
		s += fmt.Sprintf(" %d-%s", t.BitDepth, strconv.FormatFloat(float64(t.SampleRate)/1000, 'g', -1, 64))
	}
	return "[" + s + "]"
}

type BuildOptions struct {
	Disc      *regexp.Regexp
	AudioExts map[string]bool // nil uses config.Default().Scan.AudioExtSet()
	Rips      map[string]bool // unsplit single-file rip folders to leave in place
}

type candidate struct {
	source     string
	main       []*library.Item
	ed         string
	hasEdition bool
}

// Build plans renames for every release using default audio extensions.
func Build(items []*library.Item, files []string, disc *regexp.Regexp) *Plan {
	return BuildWith(items, files, BuildOptions{Disc: disc})
}

// BuildWith plans renames for every release. files lists every library file
// (relative, slash-separated). A release is one source folder with disc
// subfolders folded in; releases claiming the same target folder get an
// edition, format or counter suffix. Folders holding multiple distinct albums
// are skipped with a "mixed_folder" note rather than merged.
func BuildWith(items []*library.Item, files []string, opt BuildOptions) *Plan {
	audioExt := opt.AudioExts
	if len(audioExt) == 0 {
		audioExt = defaultAudioExt
	}
	disc := opt.Disc

	p := &Plan{}
	// Names come from repaired tag text; the tag itself is never changed.
	garbled := map[string]bool{}
	name := func(s string, it *library.Item) string {
		r, ok := text.Repair(s)
		if ok && !garbled[it.Path] {
			garbled[it.Path] = true
			p.Notes = append(p.Notes, Note{"garbled_tag", it.Path})
		}
		return r
	}

	var tagged []*library.Item
	for _, it := range items {
		switch {
		case it.Error != "":
			p.Notes = append(p.Notes, Note{"unreadable", it.Path})
		case it.Album() == "":
			p.Notes = append(p.Notes, Note{"untagged", it.Path})
		case library.AlbumDir(it.Path, disc) == ".":
			p.Notes = append(p.Notes, Note{"library_root", it.Path})
		default:
			tagged = append(tagged, it)
		}
	}

	key := func(it *library.Item) string { return library.AlbumKey(AlbumArtist(it), it.Album()) }
	albumDirs := map[string]map[string]bool{}
	for _, it := range tagged {
		k := key(it)
		if albumDirs[k] == nil {
			albumDirs[k] = map[string]bool{}
		}
		albumDirs[k][library.AlbumDir(it.Path, disc)] = true
	}

	// A track in a subfolder of another folder holding its album (a stray
	// track under Artwork/) belongs to the shallowest enclosing parent release.
	releases := map[string]map[string][]*library.Item{}
	for _, it := range tagged {
		k := key(it)
		orig := library.AlbumDir(it.Path, disc)
		best := orig
		for d := range albumDirs[k] {
			if strings.HasPrefix(orig, d+"/") && len(d) < len(best) {
				best = d
			}
		}
		if releases[best] == nil {
			releases[best] = map[string][]*library.Item{}
		}
		releases[best][k] = append(releases[best][k], it)
	}

	// Drop folders containing multiple distinct albums or an unsplit CUE rip
	// rather than merging unrelated albums or breaking a rip awaiting sleeve split.
	hasRip := func(rel string) bool {
		if len(opt.Rips) == 0 {
			return false
		}
		if opt.Rips[rel] {
			return true
		}
		for r := range opt.Rips {
			if strings.HasPrefix(r, rel+"/") || strings.HasPrefix(rel, r+"/") {
				return true
			}
		}
		return false
	}
	allSources := slices.Sorted(maps.Keys(releases))
	var sources []string
	liveReleases := make(map[string]bool, len(allSources))
	for _, rel := range allSources {
		if hasRip(rel) {
			p.Notes = append(p.Notes, Note{"unsplit_rip", rel})
			continue
		}
		if len(releases[rel]) > 1 {
			p.Notes = append(p.Notes, Note{"mixed_folder", rel})
			continue
		}
		sources = append(sources, rel)
		liveReleases[rel] = true
	}

	// Bucket all files to their nearest enclosing release in O(F * depth),
	// eliminating O(S * F) scans and automatically handling nested releases.
	filesByRel := make(map[string][]string, len(sources))
	lrcByStem := make(map[string]string, len(files)/4)
	for _, f := range files {
		if ext(f) == ".lrc" {
			stem := strings.TrimSuffix(f, path.Ext(f))
			if _, exists := lrcByStem[stem]; !exists {
				lrcByStem[stem] = f
			}
		}
		for d := path.Dir(f); ; d = path.Dir(d) {
			if liveReleases[d] {
				filesByRel[d] = append(filesByRel[d], f)
				break
			}
			if d == "." || d == "/" || d == "" {
				break
			}
		}
	}

	type baseKey struct{ artistLower, folderLower string }
	type baseCanon struct{ artist, folder string }
	wanted := map[baseKey][]candidate{}
	canon := map[baseKey]baseCanon{}
	var bases []baseKey
	for _, rel := range sources {
		var main []*library.Item
		year := 0
		for _, k := range slices.Sorted(maps.Keys(releases[rel])) {
			tracks := releases[rel][k]
			if len(tracks) > len(main) {
				main = tracks
			}
			for _, t := range tracks {
				year = max(year, t.Year())
			}
		}
		album := name(main[0].Album(), main[0])
		folder := album
		if year > 0 {
			folder = fmt.Sprintf("%s (%d)", album, year)
		}
		cleanArtist := Clean(name(AlbumArtist(main[0]), main[0]))
		cleanFolder := Clean(folder)
		bk := baseKey{strings.ToLower(cleanArtist), strings.ToLower(cleanFolder)}
		if wanted[bk] == nil {
			bases = append(bases, bk)
			canon[bk] = baseCanon{cleanArtist, cleanFolder}
		}
		ed := edition(rel, main[0].Album())
		wanted[bk] = append(wanted[bk], candidate{source: rel, main: main, ed: ed, hasEdition: ed != ""})
	}

	dest := make(map[string]string, len(sources))
	for _, bk := range bases {
		cs := wanted[bk]
		slices.SortStableFunc(cs, func(a, b candidate) int {
			if a.hasEdition != b.hasEdition {
				if !a.hasEdition {
					return -1
				}
				return 1
			}
			if c := cmp.Compare(len(b.main), len(a.main)); c != 0 {
				return c
			}
			return cmp.Compare(a.source, b.source)
		})
		artist, folder := canon[bk].artist, canon[bk].folder
		used := map[string]bool{}
		for i, c := range cs {
			dirName := folder
			if i > 0 {
				dirName = ""
				for _, extra := range []string{c.ed, formatTag(c.main)} {
					if extra == "" {
						continue
					}
					candName := Clean(folder + " " + extra)
					if !used[strings.ToLower(candName)] {
						dirName = candName
						break
					}
				}
				for n := 2; dirName == ""; n++ {
					candName := fmt.Sprintf("%s [%d]", folder, n)
					if !used[strings.ToLower(candName)] {
						dirName = candName
					}
				}
			}
			used[strings.ToLower(dirName)] = true
			dest[c.source] = artist + "/" + dirName
		}
	}

	for _, rel := range sources {
		var tracks []*library.Item
		albums := map[string]bool{}
		for _, k := range slices.Sorted(maps.Keys(releases[rel])) {
			for _, t := range releases[rel][k] {
				tracks = append(tracks, t)
				albums[t.Album()] = true
			}
		}
		discs := map[int]bool{}
		for _, t := range tracks {
			d, _ := t.Disc()
			discs[max(d, 1)] = true
		}
		multi := len(discs) > 1

		// Precompute sort keys once per track instead of running regexes inside
		// O(N log N) comparisons.
		type trackEntry struct {
			item       *library.Item
			disc       int
			track      int
			stem       string
			holdsPlain bool
		}
		entries := make([]trackEntry, len(tracks))
		for i, t := range tracks {
			d, _ := t.Disc()
			n, _ := t.Track()
			curStem := strings.TrimSuffix(path.Base(t.Path), path.Ext(t.Path))
			title := name(t.Title(), t)
			if title == "" {
				title = curStem
				if n > 0 {
					title = stripTrackPrefix(title, d, n)
				}
			}
			s := Clean(title)
			if n > 0 {
				s = fmt.Sprintf("%02d - %s", n, s)
				if multi {
					s = fmt.Sprintf("%d-%s", max(d, 1), s)
				}
			}
			entries[i] = trackEntry{item: t, disc: d, track: n, stem: s, holdsPlain: curStem == s}
		}
		// A track already holding its plain name keeps it and IDs break ties,
		// so reruns never plan a swap.
		slices.SortStableFunc(entries, func(a, b trackEntry) int {
			if c := cmp.Compare(a.disc, b.disc); c != 0 {
				return c
			}
			if c := cmp.Compare(a.track, b.track); c != 0 {
				return c
			}
			if a.holdsPlain != b.holdsPlain {
				if a.holdsPlain {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.item.ID, b.item.ID)
		})

		d := dest[rel]
		names := map[string]bool{}
		var moves []Move
		claimed := map[string]bool{}
		for _, e := range entries {
			t := e.item
			base := e.stem
			s := base
			for n := 2; names[strings.ToLower(s)]; n++ {
				s = fmt.Sprintf("%s (%d)", base, n)
			}
			names[strings.ToLower(s)] = true
			moves = append(moves, Move{t.Path, d + "/" + s + ext(t.Path)})
			claimed[t.Path] = true
			if lrc, ok := lrcByStem[strings.TrimSuffix(t.Path, path.Ext(t.Path))]; ok {
				moves = append(moves, Move{lrc, d + "/" + s + ".lrc"})
				claimed[lrc] = true
			}
		}
		for _, f := range filesByRel[rel] {
			if claimed[f] {
				continue
			}
			switch e := ext(f); {
			case audioExt[e]:
				p.Notes = append(p.Notes, Note{"audio_not_indexed", f})
			case carryExt[e]:
				moves = append(moves, Move{f, d + "/" + strings.TrimPrefix(f, rel+"/")})
			}
		}
		kept := moves[:0]
		for _, m := range moves {
			if m.Src != m.Dst {
				kept = append(kept, m)
			}
		}
		if len(kept) > 0 {
			p.Releases = append(p.Releases, Release{
				Source: rel,
				Dest:   d,
				Albums: slices.Sorted(maps.Keys(albums)),
				Moves:  kept,
			})
		}
	}
	return p
}

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}
