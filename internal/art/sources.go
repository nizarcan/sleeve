package art

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/nizarcan/sleeve/internal/config"
	"github.com/nizarcan/sleeve/internal/httpx"
	"github.com/nizarcan/sleeve/internal/library"
	"github.com/nizarcan/sleeve/internal/text"
)

// Endpoints holds the base URLs for remote cover-art providers.
type Endpoints struct {
	CAA         string
	MusicBrainz string
	Deezer      string
	ITunes      string
	Fanart      string
	LastFM      string
}

func DefaultEndpoints() Endpoints {
	return Endpoints{
		CAA:         "https://coverartarchive.org",
		MusicBrainz: "https://musicbrainz.org/ws/2",
		Deezer:      "https://api.deezer.com",
		ITunes:      "https://itunes.apple.com",
		Fanart:      "https://webservice.fanart.tv/v3",
		LastFM:      "https://ws.audioscrobbler.com/2.0",
	}
}

func (e Endpoints) withDefaults() Endpoints {
	d := DefaultEndpoints()
	if e.CAA == "" {
		e.CAA = d.CAA
	}
	if e.MusicBrainz == "" {
		e.MusicBrainz = d.MusicBrainz
	}
	if e.Deezer == "" {
		e.Deezer = d.Deezer
	}
	if e.ITunes == "" {
		e.ITunes = d.ITunes
	}
	if e.Fanart == "" {
		e.Fanart = d.Fanart
	}
	if e.LastFM == "" {
		e.LastFM = d.LastFM
	}
	return e
}

type candidate struct {
	source   string
	provider string // http provider for url; empty for local files
	url      string
	path     string
}

type source func(ctx context.Context, f *Fetcher, a *library.Album, dir string, entries []fs.DirEntry) ([]candidate, error)

var sources = map[string]source{
	"filesystem":      fromFilesystem,
	"coverartarchive": fromCAA,
	"musicbrainz":     fromMusicBrainz,
	"deezer":          fromDeezer,
	"itunes":          fromITunes,
	"fanarttv":        fromFanart,
	"lastfm":          fromLastFM,
}

func repairTag(s string) string {
	r, _ := text.Repair(s)
	return r
}

func albumQueryTags(a *library.Album) (artist, album string) {
	return repairTag(a.AlbumArtist), repairTag(a.Name)
}

// fromFilesystem adopts cover-like images from the album folder and its
// immediate subfolders (Artwork/, Scans/, CD1/ ...). Front/cover names win.
func fromFilesystem(_ context.Context, f *Fetcher, _ *library.Album, dir string, entries []fs.DirEntry) ([]candidate, error) {
	found, subdirs := scanEntries(dir, entries, f.local)
	for _, sub := range subdirs {
		subEntries, err := os.ReadDir(sub)
		if err != nil {
			continue
		}
		more, _ := scanEntries(sub, subEntries, f.local)
		found = append(found, more...)
	}
	slices.SortStableFunc(found, func(a, b string) int {
		return cmp.Compare(localRank(a, dir), localRank(b, dir))
	})
	out := make([]candidate, len(found))
	for i, p := range found {
		out[i] = candidate{source: "filesystem", path: p}
	}
	return out, nil
}

func scanEntries(dir string, entries []fs.DirEntry, re *regexp.Regexp) (images, subdirs []string) {
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		p := filepath.Join(dir, name)
		ext := filepath.Ext(name)
		switch {
		case e.IsDir():
			subdirs = append(subdirs, p)
		case config.IsImageExt(ext) && re.MatchString(strings.TrimSuffix(name, ext)):
			images = append(images, p)
		}
	}
	return images, subdirs
}

var backish = regexp.MustCompile(`(?i)\b(back|inlay|inside|inner|tray|cd|disc|booklet|rear|spine)\b`)

func localRank(p, dir string) int {
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(p), filepath.Ext(p)))
	r := 0
	if filepath.Dir(p) != dir {
		r += 10
	}
	switch {
	case base == "front" || base == "cover":
		r += 0
	case strings.Contains(base, "front"):
		r += 1
	case strings.Contains(base, "cover"):
		r += 2
	default:
		r += 3
	}
	if backish.MatchString(base) {
		r += 100
	}
	return r
}

func caaPath(kind, id string, maxWidth int) string {
	base := fmt.Sprintf("/%s/%s/front", kind, url.PathEscape(id))
	switch {
	case maxWidth <= 0:
		return base
	case maxWidth <= 250:
		return base + "-250"
	case maxWidth <= 500:
		return base + "-500"
	default:
		return base + "-1200"
	}
}

func fromCAA(_ context.Context, f *Fetcher, a *library.Album, _ string, _ []fs.DirEntry) ([]candidate, error) {
	ep := f.endpoints()
	var out []candidate
	if id := a.First("MUSICBRAINZ_ALBUMID"); id != "" {
		out = append(out, candidate{
			source:   "coverartarchive",
			provider: "coverartarchive",
			url:      ep.CAA + caaPath("release", id, f.cfg.MaxWidth),
		})
	}
	if id := a.First("MUSICBRAINZ_RELEASEGROUPID"); id != "" {
		out = append(out, candidate{
			source:   "coverartarchive",
			provider: "coverartarchive",
			url:      ep.CAA + caaPath("release-group", id, f.cfg.MaxWidth),
		})
	}
	return out, nil
}

func lucene(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func (f *Fetcher) matches(wantArtist, wantAlbum, gotArtist, gotAlbum string) bool {
	return text.Similarity(gotArtist, wantArtist) >= f.cfg.Similarity &&
		text.Similarity(gotAlbum, wantAlbum) >= f.cfg.Similarity
}

func fromMusicBrainz(ctx context.Context, f *Fetcher, a *library.Album, _ string, _ []fs.DirEntry) ([]candidate, error) {
	artist, album := albumQueryTags(a)
	if artist == "" || album == "" {
		return nil, nil
	}
	ep := f.endpoints()
	q := url.Values{
		"query": {"artist:" + lucene(artist) + " AND releasegroup:" + lucene(album)},
		"fmt":   {"json"},
		"limit": {"5"},
	}
	var res struct {
		Groups []struct {
			ID     string `json:"id"`
			Title  string `json:"title"`
			Credit []struct {
				Name       string `json:"name"`
				JoinPhrase string `json:"joinphrase"`
			} `json:"artist-credit"`
		} `json:"release-groups"`
	}
	if err := f.http.JSON(ctx, "musicbrainz", ep.MusicBrainz+"/release-group?"+q.Encode(), &res); err != nil {
		return nil, err
	}
	var out []candidate
	for _, g := range res.Groups {
		var credit strings.Builder
		for _, c := range g.Credit {
			credit.WriteString(c.Name + c.JoinPhrase)
		}
		if !f.matches(artist, album, credit.String(), g.Title) {
			continue
		}
		out = append(out, candidate{
			source:   "musicbrainz",
			provider: "coverartarchive",
			url:      ep.CAA + caaPath("release-group", g.ID, f.cfg.MaxWidth),
		})
	}
	return out, nil
}

func fromDeezer(ctx context.Context, f *Fetcher, a *library.Album, _ string, _ []fs.DirEntry) ([]candidate, error) {
	artist, album := albumQueryTags(a)
	if artist == "" || album == "" {
		return nil, nil
	}
	ep := f.endpoints()
	q := url.Values{"q": {"artist:" + lucene(artist) + " album:" + lucene(album)}, "limit": {"10"}}
	var res struct {
		Error *struct {
			Type    string `json:"type"`
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Data []struct {
			Title  string `json:"title"`
			XL     string `json:"cover_xl"`
			Big    string `json:"cover_big"`
			Artist struct {
				Name string `json:"name"`
			} `json:"artist"`
		} `json:"data"`
	}
	if err := f.http.JSON(ctx, "deezer", ep.Deezer+"/search/album?"+q.Encode(), &res); err != nil {
		return nil, err
	}
	if res.Error != nil {
		return nil, fmt.Errorf("deezer error %d (%s): %s", res.Error.Code, res.Error.Type, res.Error.Message)
	}
	var out []candidate
	for _, d := range res.Data {
		if !f.matches(artist, album, d.Artist.Name, d.Title) {
			continue
		}
		u := d.XL
		if u == "" {
			u = d.Big
		}
		if u != "" {
			out = append(out, candidate{source: "deezer", provider: "deezer", url: u})
		}
	}
	return out, nil
}

var itunesSize = regexp.MustCompile(`/\d+x\d+bb\.`)

func fromITunes(ctx context.Context, f *Fetcher, a *library.Album, _ string, _ []fs.DirEntry) ([]candidate, error) {
	artist, album := albumQueryTags(a)
	if artist == "" || album == "" {
		return nil, nil
	}
	ep := f.endpoints()
	q := url.Values{"term": {artist + " " + album}, "entity": {"album"}, "media": {"music"}, "limit": {"10"}}
	var res struct {
		Results []struct {
			Artist     string `json:"artistName"`
			Collection string `json:"collectionName"`
			Art        string `json:"artworkUrl100"`
		} `json:"results"`
	}
	if err := f.http.JSON(ctx, "itunes", ep.ITunes+"/search?"+q.Encode(), &res); err != nil {
		return nil, err
	}
	size := f.cfg.MaxWidth
	if size <= 0 {
		size = 1200
	} else {
		size = max(size, 600)
	}
	var out []candidate
	for _, r := range res.Results {
		if r.Art == "" || !f.matches(artist, album, r.Artist, r.Collection) {
			continue
		}
		u := itunesSize.ReplaceAllString(r.Art, fmt.Sprintf("/%dx%dbb.", size, size))
		out = append(out, candidate{source: "itunes", provider: "itunes", url: u})
	}
	return out, nil
}

func fromFanart(ctx context.Context, f *Fetcher, a *library.Album, _ string, _ []fs.DirEntry) ([]candidate, error) {
	id := a.First("MUSICBRAINZ_RELEASEGROUPID")
	if f.cfg.FanartKey == "" || id == "" {
		return nil, nil
	}
	ep := f.endpoints()
	type fanartCover struct {
		URL   string `json:"url"`
		Likes string `json:"likes"`
	}
	var res struct {
		Albums map[string]struct {
			Covers []fanartCover `json:"albumcover"`
		} `json:"albums"`
	}
	u := ep.Fanart + "/music/albums/" + url.PathEscape(id) + "?api_key=" + url.QueryEscape(f.cfg.FanartKey)
	if err := f.http.JSON(ctx, "fanarttv", u, &res); err != nil {
		if httpx.IsStatus(err, 404) {
			return nil, nil
		}
		return nil, err
	}
	covers := slices.Clone(res.Albums[id].Covers)
	slices.SortStableFunc(covers, func(a, b fanartCover) int {
		la, _ := strconv.Atoi(a.Likes)
		lb, _ := strconv.Atoi(b.Likes)
		return cmp.Compare(lb, la) // highest likes first
	})
	var out []candidate
	for _, c := range covers {
		if c.URL != "" {
			out = append(out, candidate{source: "fanarttv", provider: "fanarttv", url: c.URL})
		}
	}
	return out, nil
}

func fromLastFM(ctx context.Context, f *Fetcher, a *library.Album, _ string, _ []fs.DirEntry) ([]candidate, error) {
	artist, album := albumQueryTags(a)
	if f.cfg.LastFMKey == "" || artist == "" || album == "" {
		return nil, nil
	}
	ep := f.endpoints()
	q := url.Values{
		"method":      {"album.getinfo"},
		"api_key":     {f.cfg.LastFMKey},
		"artist":      {artist},
		"album":       {album},
		"autocorrect": {"1"},
		"format":      {"json"},
	}
	var res struct {
		Error   int    `json:"error"`
		Message string `json:"message"`
		Album   struct {
			Name   string `json:"name"`
			Artist string `json:"artist"`
			Image  []struct {
				URL  string `json:"#text"`
				Size string `json:"size"`
			} `json:"image"`
		} `json:"album"`
	}
	if err := f.http.JSON(ctx, "lastfm", ep.LastFM+"/?"+q.Encode(), &res); err != nil {
		return nil, err
	}
	if res.Error != 0 {
		// Error 6 is "Album not found"; other codes (10 invalid key, 29 rate limit, etc.) are errors.
		if res.Error == 6 {
			return nil, nil
		}
		return nil, fmt.Errorf("lastfm error %d: %s", res.Error, res.Message)
	}
	if !f.matches(artist, album, res.Album.Artist, res.Album.Name) {
		return nil, nil
	}
	for _, size := range []string{"mega", "extralarge"} {
		for _, img := range res.Album.Image {
			if img.Size == size && img.URL != "" {
				return []candidate{{source: "lastfm", provider: "lastfm", url: img.URL}}, nil
			}
		}
	}
	return nil, nil
}
