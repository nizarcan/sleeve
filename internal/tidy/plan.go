// Package tidy renames a library into
//
//	<Album Artist>/<Album> (<Year>)/[D-]NN - Title.ext
//
// without touching tags, and leans it down to audio, one cover per album and
// matching .lrc lyrics.
package tidy

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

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
	audioExt = map[string]bool{".flac": true, ".mp3": true, ".m4a": true, ".mp4": true, ".m4b": true, ".aac": true,
		".alac": true, ".ogg": true, ".oga": true, ".opus": true, ".wav": true, ".aif": true, ".aiff": true,
		".wma": true, ".ape": true, ".wv": true, ".mpc": true, ".dsf": true, ".dff": true}
	imageExt = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".gif": true}
	// Files that move with a release; everything else is left for Lean.
	carryExt   = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".cue": true}
	groupRe    = regexp.MustCompile(`[(\[{]([^()\[\]{}]+)[)\]}]`)
	notEdition = regexp.MustCompile(`(?i)^(\d{4}([-–, ]+\d{4})?|.*\b(flac|mp3|aac|alac|wav|web|cd|vinyl|lp|hi-?res|mqa|tidal|atmos|e-ac-3|pmedia)\b.*` +
		`|.*\d+\s*(bit|khz)\b.*|\d+([-_/,.]\d+)+|\d{3}|\{.*|[\d\s,-]+|e|m)$`)
)

func ext(p string) string { return strings.ToLower(path.Ext(p)) }

// AlbumArtist picks the folder artist like Navidrome: the first album artist
// (ALBUMARTISTS, else ALBUMARTIST split on " feat. ", " / ", ...), "Various
// Artists" for compilations, else the first track artist.
func AlbumArtist(it *library.Item) string {
	pick := func(multi, single string) string {
		for _, v := range it.Tags[multi] {
			if v = strings.TrimSpace(v); v != "" {
				return v
			}
		}
		for _, v := range it.Tags[single] {
			if v = library.FirstArtist(v); v != "" {
				return v
			}
		}
		return ""
	}
	if a := pick("ALBUMARTISTS", "ALBUMARTIST"); a != "" {
		return a
	}
	if c := it.Tag("COMPILATION"); c == "1" || strings.EqualFold(c, "true") {
		return "Various Artists"
	}
	if a := pick("ARTISTS", "ARTIST"); a != "" {
		return a
	}
	return "[Unknown Artist]"
}

// edition keeps bracketed source-folder fragments that name an edition
// ("Deluxe", "Remastered 2011") and drops rip details.
func edition(source, album string) string {
	var keep []string
	for _, m := range groupRe.FindAllStringSubmatch(path.Base(source), -1) {
		g := strings.TrimSpace(m[1])
		if !notEdition.MatchString(g) && !strings.Contains(strings.ToLower(album), strings.ToLower(g)) {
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

type candidate struct {
	source string
	main   []*library.Item
}

// Build plans renames for every release. files lists every library file
// (relative, slash-separated). A release is one source folder with disc
// subfolders folded in; releases claiming the same target folder get an
// edition, format or counter suffix.
func Build(items []*library.Item, files []string, disc *regexp.Regexp) *Plan {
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
	fileSet := make(map[string]bool, len(files))
	for _, f := range files {
		fileSet[f] = true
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
	// track under Artwork/) belongs to that parent release.
	releases := map[string]map[string][]*library.Item{}
	for _, it := range tagged {
		rel := library.AlbumDir(it.Path, disc)
		for d := range albumDirs[key(it)] {
			if strings.HasPrefix(rel, d+"/") && (len(d) < len(rel)) {
				rel = d
			}
		}
		if releases[rel] == nil {
			releases[rel] = map[string][]*library.Item{}
		}
		releases[rel][key(it)] = append(releases[rel][key(it)], it)
	}
	sources := make([]string, 0, len(releases))
	for rel := range releases {
		sources = append(sources, rel)
	}
	sort.Strings(sources)

	wanted := map[[2]string][]candidate{}
	var bases [][2]string
	for _, rel := range sources {
		var main []*library.Item
		year := 0
		for _, k := range sortedKeys(releases[rel]) {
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
		base := [2]string{Clean(name(AlbumArtist(main[0]), main[0])), Clean(folder)}
		if wanted[base] == nil {
			bases = append(bases, base)
		}
		wanted[base] = append(wanted[base], candidate{rel, main})
	}
	dest := map[string]string{}
	for _, base := range bases {
		cs := wanted[base]
		sort.SliceStable(cs, func(i, j int) bool {
			ei, ej := edition(cs[i].source, cs[i].main[0].Album()) != "", edition(cs[j].source, cs[j].main[0].Album()) != ""
			if ei != ej {
				return !ei
			}
			if len(cs[i].main) != len(cs[j].main) {
				return len(cs[i].main) > len(cs[j].main)
			}
			return cs[i].source < cs[j].source
		})
		artist, folder := base[0], base[1]
		used := map[string]bool{}
		for i, c := range cs {
			name := folder
			if i > 0 {
				name = ""
				for _, extra := range []string{edition(c.source, c.main[0].Album()), formatTag(c.main)} {
					if extra != "" && !used[Clean(folder+" "+extra)] {
						name = Clean(folder + " " + extra)
						break
					}
				}
				for n := 2; name == ""; n++ {
					if !used[fmt.Sprintf("%s [%d]", folder, n)] {
						name = fmt.Sprintf("%s [%d]", folder, n)
					}
				}
			}
			used[name] = true
			dest[c.source] = artist + "/" + name
		}
	}

	for _, rel := range sources {
		var tracks []*library.Item
		albums := map[string]bool{}
		for _, k := range sortedKeys(releases[rel]) {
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
		stem := func(t *library.Item) string {
			n, _ := t.Track()
			title := name(t.Title(), t)
			if title == "" {
				title = strings.TrimSuffix(path.Base(t.Path), path.Ext(t.Path))
			}
			s := Clean(title)
			if n > 0 {
				s = fmt.Sprintf("%02d - %s", n, s)
				if multi {
					d, _ := t.Disc()
					s = fmt.Sprintf("%d-%s", max(d, 1), s)
				}
			}
			return s
		}
		// A track already holding its plain name keeps it and IDs break ties,
		// so reruns never plan a swap.
		sort.SliceStable(tracks, func(i, j int) bool {
			a, b := tracks[i], tracks[j]
			da, _ := a.Disc()
			db, _ := b.Disc()
			if da != db {
				return da < db
			}
			na, _ := a.Track()
			nb, _ := b.Track()
			if na != nb {
				return na < nb
			}
			ha := strings.TrimSuffix(path.Base(a.Path), path.Ext(a.Path)) == stem(a)
			hb := strings.TrimSuffix(path.Base(b.Path), path.Ext(b.Path)) == stem(b)
			if ha != hb {
				return ha
			}
			return a.ID < b.ID
		})

		d := dest[rel]
		names := map[string]bool{}
		var moves []Move
		claimed := map[string]bool{}
		for _, t := range tracks {
			base := stem(t)
			s := base
			for n := 2; names[strings.ToLower(s)]; n++ {
				s = fmt.Sprintf("%s (%d)", base, n)
			}
			names[strings.ToLower(s)] = true
			moves = append(moves, Move{t.Path, d + "/" + s + ext(t.Path)})
			claimed[t.Path] = true
			if lrc := strings.TrimSuffix(t.Path, path.Ext(t.Path)) + ".lrc"; fileSet[lrc] {
				moves = append(moves, Move{lrc, d + "/" + s + ".lrc"})
				claimed[lrc] = true
			}
		}
		var nested []string
		for _, other := range sources {
			if other != rel && strings.HasPrefix(other, rel+"/") {
				nested = append(nested, other)
			}
		}
		for _, f := range files {
			if !strings.HasPrefix(f, rel+"/") || claimed[f] || hasPrefixDir(f, nested) {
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
			p.Releases = append(p.Releases, Release{Source: rel, Dest: d, Albums: sortedKeys(albums), Moves: kept})
		}
	}
	return p
}

func hasPrefixDir(f string, dirs []string) bool {
	for _, d := range dirs {
		if strings.HasPrefix(f, d+"/") {
			return true
		}
	}
	return false
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
