package art

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/nizarcan/sleeve/internal/httpx"
	"github.com/nizarcan/sleeve/internal/library"
	"github.com/nizarcan/sleeve/internal/text"
)

var (
	CAAURL         = "https://coverartarchive.org"
	MusicBrainzURL = "https://musicbrainz.org/ws/2"
	DeezerURL      = "https://api.deezer.com"
	ITunesURL      = "https://itunes.apple.com"
	FanartURL      = "https://webservice.fanart.tv/v3"
	LastFMURL      = "https://ws.audioscrobbler.com/2.0"
)

type candidate struct {
	source   string
	provider string // http provider for url; empty for local files
	url      string
	path     string
}

type source func(ctx context.Context, f *Fetcher, a *library.Album, dir string) ([]candidate, error)

var sources = map[string]source{
	"filesystem":      fromFilesystem,
	"coverartarchive": fromCAA,
	"musicbrainz":     fromMusicBrainz,
	"deezer":          fromDeezer,
	"itunes":          fromITunes,
	"fanarttv":        fromFanart,
	"lastfm":          fromLastFM,
}

var imageExt = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".gif": true}

// fromFilesystem adopts cover-like images from the album folder and its
// immediate subfolders (Artwork/, Scans/, CD1/ ...). Front/cover names win.
func fromFilesystem(_ context.Context, f *Fetcher, _ *library.Album, dir string) ([]candidate, error) {
	found, subdirs := localImages(dir, f.local)
	for _, sub := range subdirs {
		more, _ := localImages(sub, f.local)
		found = append(found, more...)
	}
	sort.SliceStable(found, func(i, j int) bool { return localRank(found[i], dir) < localRank(found[j], dir) })
	out := make([]candidate, len(found))
	for i, p := range found {
		out[i] = candidate{source: "filesystem", path: p}
	}
	return out, nil
}

func localImages(dir string, re *regexp.Regexp) (images, subdirs []string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil
	}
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
		case imageExt[strings.ToLower(ext)] && re.MatchString(strings.TrimSuffix(name, ext)):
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

func caaSize(maxWidth int) string {
	switch {
	case maxWidth > 0 && maxWidth <= 250:
		return "250"
	case maxWidth > 0 && maxWidth <= 500:
		return "500"
	}
	return "1200"
}

func fromCAA(_ context.Context, f *Fetcher, a *library.Album, _ string) ([]candidate, error) {
	size := caaSize(f.cfg.MaxWidth)
	var out []candidate
	if id := a.First("MUSICBRAINZ_ALBUMID"); id != "" {
		out = append(out, candidate{source: "coverartarchive", provider: "coverartarchive",
			url: fmt.Sprintf(CAAURL+"/release/%s/front-%s", url.PathEscape(id), size)})
	}
	if id := a.First("MUSICBRAINZ_RELEASEGROUPID"); id != "" {
		out = append(out, candidate{source: "coverartarchive", provider: "coverartarchive",
			url: fmt.Sprintf(CAAURL+"/release-group/%s/front-%s", url.PathEscape(id), size)})
	}
	return out, nil
}

func lucene(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func (f *Fetcher) matches(a *library.Album, artist, album string) bool {
	return text.Similarity(artist, a.AlbumArtist) >= f.cfg.Similarity && text.Similarity(album, a.Name) >= f.cfg.Similarity
}

func fromMusicBrainz(ctx context.Context, f *Fetcher, a *library.Album, _ string) ([]candidate, error) {
	if a.AlbumArtist == "" || a.Name == "" {
		return nil, nil
	}
	q := url.Values{
		"query": {"artist:" + lucene(a.AlbumArtist) + " AND releasegroup:" + lucene(a.Name)},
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
	if err := f.http.JSON(ctx, "musicbrainz", MusicBrainzURL+"/release-group?"+q.Encode(), &res); err != nil {
		return nil, err
	}
	var out []candidate
	for _, g := range res.Groups {
		var credit strings.Builder
		for _, c := range g.Credit {
			credit.WriteString(c.Name + c.JoinPhrase)
		}
		if !f.matches(a, credit.String(), g.Title) {
			continue
		}
		out = append(out, candidate{source: "musicbrainz", provider: "coverartarchive",
			url: fmt.Sprintf(CAAURL+"/release-group/%s/front-%s", g.ID, caaSize(f.cfg.MaxWidth))})
	}
	return out, nil
}

func fromDeezer(ctx context.Context, f *Fetcher, a *library.Album, _ string) ([]candidate, error) {
	if a.AlbumArtist == "" || a.Name == "" {
		return nil, nil
	}
	q := url.Values{"q": {"artist:" + lucene(a.AlbumArtist) + " album:" + lucene(a.Name)}, "limit": {"10"}}
	var res struct {
		Data []struct {
			Title  string `json:"title"`
			XL     string `json:"cover_xl"`
			Big    string `json:"cover_big"`
			Artist struct {
				Name string `json:"name"`
			} `json:"artist"`
		} `json:"data"`
	}
	if err := f.http.JSON(ctx, "deezer", DeezerURL+"/search/album?"+q.Encode(), &res); err != nil {
		return nil, err
	}
	var out []candidate
	for _, d := range res.Data {
		if !f.matches(a, d.Artist.Name, d.Title) {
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

func fromITunes(ctx context.Context, f *Fetcher, a *library.Album, _ string) ([]candidate, error) {
	if a.AlbumArtist == "" || a.Name == "" {
		return nil, nil
	}
	q := url.Values{"term": {a.AlbumArtist + " " + a.Name}, "entity": {"album"}, "media": {"music"}, "limit": {"10"}}
	var res struct {
		Results []struct {
			Artist     string `json:"artistName"`
			Collection string `json:"collectionName"`
			Art        string `json:"artworkUrl100"`
		} `json:"results"`
	}
	if err := f.http.JSON(ctx, "itunes", ITunesURL+"/search?"+q.Encode(), &res); err != nil {
		return nil, err
	}
	size := max(f.cfg.MaxWidth, 600)
	var out []candidate
	for _, r := range res.Results {
		if r.Art == "" || !f.matches(a, r.Artist, r.Collection) {
			continue
		}
		u := itunesSize.ReplaceAllString(r.Art, fmt.Sprintf("/%dx%dbb.", size, size))
		out = append(out, candidate{source: "itunes", provider: "itunes", url: u})
	}
	return out, nil
}

func fromFanart(ctx context.Context, f *Fetcher, a *library.Album, _ string) ([]candidate, error) {
	id := a.First("MUSICBRAINZ_RELEASEGROUPID")
	if f.cfg.FanartKey == "" || id == "" {
		return nil, nil
	}
	var res struct {
		Albums map[string]struct {
			Covers []struct {
				URL   string `json:"url"`
				Likes string `json:"likes"`
			} `json:"albumcover"`
		} `json:"albums"`
	}
	u := FanartURL + "/music/albums/" + url.PathEscape(id) + "?api_key=" + url.QueryEscape(f.cfg.FanartKey)
	if err := f.http.JSON(ctx, "fanarttv", u, &res); err != nil {
		if httpx.IsStatus(err, 404) {
			return nil, nil
		}
		return nil, err
	}
	var out []candidate
	for _, c := range res.Albums[id].Covers {
		out = append(out, candidate{source: "fanarttv", provider: "fanarttv", url: c.URL})
	}
	return out, nil
}

func fromLastFM(ctx context.Context, f *Fetcher, a *library.Album, _ string) ([]candidate, error) {
	if f.cfg.LastFMKey == "" || a.AlbumArtist == "" || a.Name == "" {
		return nil, nil
	}
	q := url.Values{"method": {"album.getinfo"}, "api_key": {f.cfg.LastFMKey}, "artist": {a.AlbumArtist},
		"album": {a.Name}, "autocorrect": {"1"}, "format": {"json"}}
	var res struct {
		Album struct {
			Name   string `json:"name"`
			Artist string `json:"artist"`
			Image  []struct {
				URL  string `json:"#text"`
				Size string `json:"size"`
			} `json:"image"`
		} `json:"album"`
	}
	if err := f.http.JSON(ctx, "lastfm", LastFMURL+"/?"+q.Encode(), &res); err != nil {
		return nil, err
	}
	if !f.matches(a, res.Album.Artist, res.Album.Name) {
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
