package library

import (
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nizarcan/sleeve/internal/text"
)

type Item struct {
	ID         int64
	Path       string // relative to the library directory, slash-separated
	Mtime      int64
	Size       int64
	ScannedAt  int64
	Error      string
	Format     string
	Codec      string
	Length     time.Duration
	Bitrate    int
	SampleRate int
	BitDepth   int
	Channels   int
	Images     int
	Tags       map[string][]string

	LyricsStatus  string
	LyricsChecked int64
}

func (it *Item) Tag(key string) string {
	if v := it.Tags[strings.ToUpper(key)]; len(v) > 0 {
		return v[0]
	}
	return ""
}

func (it *Item) Title() string  { return it.Tag("TITLE") }
func (it *Item) Artist() string { return it.Tag("ARTIST") }
func (it *Item) Album() string  { return it.Tag("ALBUM") }

// AlbumArtist picks the primary album artist like Navidrome: the first
// ALBUMARTISTS entry, else ALBUMARTIST / "ALBUM ARTIST" (split on " feat. ",
// " / ", ...), "Various Artists" for compilations, else the first ARTISTS/ARTIST.
func (it *Item) AlbumArtist() string {
	pick := func(multi string, singles ...string) string {
		for _, v := range it.Tags[multi] {
			if v = strings.TrimSpace(v); v != "" {
				return v
			}
		}
		for _, single := range singles {
			for _, v := range it.Tags[single] {
				if v = FirstArtist(v); v != "" {
					return v
				}
			}
		}
		return ""
	}
	if a := pick("ALBUMARTISTS", "ALBUMARTIST", "ALBUM ARTIST"); a != "" {
		return a
	}
	if c := it.Tag("COMPILATION"); c == "1" || strings.EqualFold(c, "true") {
		return "Various Artists"
	}
	return pick("ARTISTS", "ARTIST")
}

func (it *Item) Track() (int, int) {
	n, t := text.NumPair(it.Tag("TRACKNUMBER"))
	if t == 0 {
		t, _ = strconv.Atoi(it.Tag("TRACKTOTAL"))
	}
	if t == 0 {
		t, _ = strconv.Atoi(it.Tag("TOTALTRACKS"))
	}
	return n, t
}

func (it *Item) Disc() (int, int) {
	n, t := text.NumPair(it.Tag("DISCNUMBER"))
	if t == 0 {
		t, _ = strconv.Atoi(it.Tag("DISCTOTAL"))
	}
	if t == 0 {
		t, _ = strconv.Atoi(it.Tag("TOTALDISCS"))
	}
	return n, t
}

var yearTagKeys = []string{"DATE", "RECORDINGDATE", "YEAR", "RELEASEDATE", "ORIGINALDATE", "ORIGINALYEAR"}

// Year follows Navidrome: recording date, then release date, then original date.
func (it *Item) Year() int {
	for _, k := range yearTagKeys {
		if y := text.Year(it.Tag(k)); y > 0 {
			return y
		}
	}
	return 0
}

// Navidrome's default separators for single-valued ARTIST/ALBUMARTIST tags.
var artistSplit = regexp.MustCompile(`(?i) / | feat\.? | ft\.? |; `)

// FirstArtist returns the first of possibly several artists in a tag value.
func FirstArtist(s string) string {
	return strings.TrimSpace(artistSplit.Split(s, 2)[0])
}

var syncedRe = regexp.MustCompile(`\[\d{1,3}:\d{2}([.:]\d{1,3})?\]`)

func IsSynced(lyrics string) bool { return syncedRe.MatchString(lyrics) }

func itoa(n int) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}

// Field resolves a query/format field. Unknown names fall back to raw tags.
func (it *Item) Field(name string) string {
	switch name {
	case "path":
		return it.Path
	case "dir":
		return path.Dir(it.Path)
	case "filename":
		return path.Base(it.Path)
	case "ext":
		return strings.TrimPrefix(path.Ext(it.Path), ".")
	case "id":
		return strconv.FormatInt(it.ID, 10)
	case "title":
		return it.Title()
	case "artist":
		return it.Artist()
	case "albumartist":
		return it.AlbumArtist()
	case "album":
		return it.Album()
	case "track":
		n, _ := it.Track()
		return itoa(n)
	case "tracktotal":
		_, t := it.Track()
		return itoa(t)
	case "disc":
		n, _ := it.Disc()
		return itoa(n)
	case "disctotal":
		_, t := it.Disc()
		return itoa(t)
	case "year":
		return itoa(it.Year())
	case "format":
		return it.Format
	case "codec":
		return it.Codec
	case "length":
		return strconv.Itoa(int(it.Length.Seconds()))
	case "time":
		s := int(it.Length.Seconds())
		return strconv.Itoa(s/60) + ":" + pad2(s%60)
	case "bitrate":
		return itoa(it.Bitrate)
	case "samplerate":
		return itoa(it.SampleRate)
	case "bitdepth":
		return itoa(it.BitDepth)
	case "channels":
		return itoa(it.Channels)
	case "size":
		return strconv.FormatInt(it.Size, 10)
	case "mtime":
		return time.Unix(0, it.Mtime).UTC().Format(time.RFC3339)
	case "images", "art":
		return itoa(it.Images)
	case "error":
		return it.Error
	case "lyrics_status":
		return it.LyricsStatus
	case "lyrics":
		return it.Tag("LYRICS")
	case "mb_trackid":
		return it.Tag("MUSICBRAINZ_TRACKID")
	case "mb_releasetrackid":
		return it.Tag("MUSICBRAINZ_RELEASETRACKID")
	case "mb_albumid":
		return it.Tag("MUSICBRAINZ_ALBUMID")
	case "mb_releasegroupid":
		return it.Tag("MUSICBRAINZ_RELEASEGROUPID")
	case "mb_artistid":
		return it.Tag("MUSICBRAINZ_ARTISTID")
	case "mb_albumartistid":
		return it.Tag("MUSICBRAINZ_ALBUMARTISTID")
	}
	return strings.Join(it.Tags[strings.ToUpper(name)], "; ")
}

func pad2(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

type Album struct {
	Dir         string
	Key         string
	AlbumArtist string
	Name        string
	Items       []*Item
	State       AlbumState
	// Mixed is set when another album shares Dir.
	Mixed bool
}

type AlbumState struct {
	ArtStatus  string
	ArtSource  string
	ArtChecked int64
	ArtURL     string
}

func (a *Album) Year() int {
	for _, it := range a.Items {
		if y := it.Year(); y > 0 {
			return y
		}
	}
	return 0
}

// First returns the first non-empty tag value across the album's tracks.
func (a *Album) First(key string) string {
	for _, it := range a.Items {
		if v := it.Tag(key); v != "" {
			return v
		}
	}
	return ""
}

func (a *Album) HasEmbeddedArt() bool {
	for _, it := range a.Items {
		if it.Images > 0 {
			return true
		}
	}
	return false
}

func (a *Album) Field(name string) string {
	switch name {
	case "dir", "path":
		return a.Dir
	case "albumartist", "artist":
		return a.AlbumArtist
	case "album":
		return a.Name
	case "year":
		return itoa(a.Year())
	case "tracks":
		return strconv.Itoa(len(a.Items))
	case "art_status":
		return a.State.ArtStatus
	case "art_source":
		return a.State.ArtSource
	case "art_url":
		return a.State.ArtURL
	case "embedded":
		if a.HasEmbeddedArt() {
			return "1"
		}
		return ""
	case "mixed":
		if a.Mixed {
			return "1"
		}
		return ""
	case "format":
		seen := map[string]bool{}
		var out []string
		for _, it := range a.Items {
			if !seen[it.Format] {
				seen[it.Format] = true
				out = append(out, it.Format)
			}
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	case "length":
		var d time.Duration
		for _, it := range a.Items {
			d += it.Length
		}
		return strconv.Itoa(int(d.Seconds()))
	case "size":
		var s int64
		for _, it := range a.Items {
			s += it.Size
		}
		return strconv.FormatInt(s, 10)
	}
	if len(a.Items) > 0 {
		return a.Items[0].Field(name)
	}
	return ""
}

// AlbumDir folds disc subfolders ("CD1", "Disc 2") into the album folder.
func AlbumDir(itemPath string, disc *regexp.Regexp) string {
	dir := path.Dir(itemPath)
	if disc != nil && dir != "." && disc.MatchString(path.Base(dir)) {
		return path.Dir(dir)
	}
	return dir
}

func AlbumKey(albumArtist, album string) string {
	return text.Normalize(albumArtist) + "\x00" + text.Normalize(album)
}

// Group derives albums from items: one album per folded directory, album
// artist and album title. Items without a readable file are excluded.
func Group(items []*Item, disc *regexp.Regexp) []*Album {
	byKey := map[[2]string]*Album{}
	var out []*Album
	for _, it := range items {
		if it.Error != "" {
			continue
		}
		dir := AlbumDir(it.Path, disc)
		key := AlbumKey(it.AlbumArtist(), it.Album())
		k := [2]string{dir, key}
		a := byKey[k]
		if a == nil {
			a = &Album{Dir: dir, Key: key, AlbumArtist: it.AlbumArtist(), Name: it.Album()}
			byKey[k] = a
			out = append(out, a)
		}
		a.Items = append(a.Items, it)
	}
	perDir := map[string]int{}
	for _, a := range out {
		perDir[a.Dir]++
	}
	for _, a := range out {
		a.Mixed = perDir[a.Dir] > 1
		sort.Slice(a.Items, func(i, j int) bool { return a.Items[i].Path < a.Items[j].Path })
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir < out[j].Dir
		}
		return out[i].Key < out[j].Key
	})
	return out
}
