package main

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/nizarcan/sleeve/internal/library"
	"github.com/nizarcan/sleeve/internal/query"
	"github.com/nizarcan/sleeve/internal/text"
)

func cmdList(_ context.Context, a *app, args []string) error {
	fs := flags("ls")
	albumsMode := fs.Bool("a", false, "list albums")
	format := fs.String("f", "", "output template, e.g. '$albumartist - $album ($year)'")
	if err := fs.Parse(args); err != nil {
		return err
	}
	items, albums, err := a.load()
	if err != nil {
		return err
	}
	if *albumsMode {
		q, err := query.Parse(fs.Args(), albumDefaults...)
		if err != nil {
			return err
		}
		f := *format
		if f == "" {
			f = "$albumartist - $album ($year)"
		}
		for _, al := range query.Filter(q, albums) {
			fmt.Println(os.Expand(f, al.Field))
		}
		return nil
	}
	q, err := query.Parse(fs.Args(), itemDefaults...)
	if err != nil {
		return err
	}
	f := *format
	if f == "" {
		f = "$artist - $album - $title"
	}
	for _, it := range query.Filter(q, items) {
		fmt.Println(os.Expand(f, it.Field))
	}
	return nil
}

func cmdStats(_ context.Context, a *app, args []string) error {
	fs := flags("stats")
	if err := fs.Parse(args); err != nil {
		return err
	}
	q, err := query.Parse(fs.Args(), itemDefaults...)
	if err != nil {
		return err
	}
	items, _, err := a.load()
	if err != nil {
		return err
	}
	items = query.Filter(q, items)
	albums := library.Group(items, a.disc)
	states, err := a.db.AlbumStates()
	if err != nil {
		return err
	}

	var size int64
	var length time.Duration
	formats := map[string]int{}
	lyr := map[string]int{}
	artists := map[string]bool{}
	unreadable := 0
	for _, it := range items {
		size += it.Size
		length += it.Length
		if it.Error != "" {
			unreadable++
			continue
		}
		formats[it.Format]++
		lyr[orNone(it.LyricsStatus)]++
		artists[text.Normalize(it.AlbumArtist())] = true
	}
	art := map[string]int{}
	for _, al := range albums {
		art[orNone(states[[2]string{al.Dir, al.Key}].ArtStatus)]++
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "tracks\t%d\n", len(items))
	fmt.Fprintf(w, "albums\t%d\n", len(albums))
	fmt.Fprintf(w, "album artists\t%d\n", len(artists))
	fmt.Fprintf(w, "size\t%.1f GiB\n", float64(size)/(1<<30))
	fmt.Fprintf(w, "length\t%s\n", length.Round(time.Minute))
	fmt.Fprintf(w, "unreadable\t%d\n", unreadable)
	fmt.Fprintf(w, "formats\t%s\n", counts(formats))
	fmt.Fprintf(w, "art\t%s\n", counts(art))
	fmt.Fprintf(w, "lyrics\t%s\n", counts(lyr))
	return w.Flush()
}

func orNone(s string) string {
	if s == "" {
		return "unchecked"
	}
	return s
}

func counts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return m[keys[i]] > m[keys[j]] || m[keys[i]] == m[keys[j]] && keys[i] < keys[j] })
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%d", k, m[k])
	}
	return strings.Join(parts, " ")
}

func cmdMissing(_ context.Context, a *app, args []string) error {
	fs := flags("missing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	q, err := query.Parse(fs.Args(), albumDefaults...)
	if err != nil {
		return err
	}
	_, albums, err := a.load()
	if err != nil {
		return err
	}
	for _, al := range query.Filter(q, albums) {
		type disc struct {
			total int
			have  map[int]bool
		}
		discs := map[int]*disc{}
		for _, it := range al.Items {
			d, _ := it.Disc()
			n, t := it.Track()
			if discs[d] == nil {
				discs[d] = &disc{have: map[int]bool{}}
			}
			discs[d].have[n] = true
			discs[d].total = max(discs[d].total, t)
		}
		var nums []int
		for d := range discs {
			nums = append(nums, d)
		}
		sort.Ints(nums)
		var gaps []string
		for _, d := range nums {
			ds := discs[d]
			top := ds.total
			for n := range ds.have {
				top = max(top, n)
			}
			for n := 1; n <= top; n++ {
				if ds.have[n] {
					continue
				}
				if len(nums) > 1 || d > 1 {
					gaps = append(gaps, fmt.Sprintf("%d-%d", d, n))
				} else {
					gaps = append(gaps, strconv.Itoa(n))
				}
			}
		}
		if len(gaps) > 0 {
			fmt.Printf("%s - %s: missing %s\n", al.AlbumArtist, al.Name, strings.Join(gaps, ", "))
		}
	}
	return nil
}

func cmdDupes(_ context.Context, a *app, args []string) error {
	fs := flags("dupes")
	albumsMode := fs.Bool("a", false, "duplicate albums (same album artist and title in several folders)")
	keys := fs.String("k", "", "comma-separated key fields (default mb_trackid, else artist,title,length)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	items, albums, err := a.load()
	if err != nil {
		return err
	}
	if *albumsMode {
		q, err := query.Parse(fs.Args(), albumDefaults...)
		if err != nil {
			return err
		}
		groups := map[string][]*library.Album{}
		var order []string
		for _, al := range query.Filter(q, albums) {
			if al.Name == "" {
				continue
			}
			if groups[al.Key] == nil {
				order = append(order, al.Key)
			}
			groups[al.Key] = append(groups[al.Key], al)
		}
		for _, k := range order {
			if g := groups[k]; len(g) > 1 {
				fmt.Printf("%s - %s\n", g[0].AlbumArtist, g[0].Name)
				for _, al := range g {
					fmt.Printf("  %s  [%s, %d tracks]\n", al.Dir, al.Field("format"), len(al.Items))
				}
			}
		}
		return nil
	}
	q, err := query.Parse(fs.Args(), itemDefaults...)
	if err != nil {
		return err
	}
	keyOf := func(it *library.Item) string {
		if *keys != "" {
			var parts []string
			for _, k := range strings.Split(*keys, ",") {
				parts = append(parts, text.Normalize(it.Field(strings.TrimSpace(k))))
			}
			return strings.Join(parts, "\x00")
		}
		if id := it.Field("mb_trackid"); id != "" {
			return "mb:" + id
		}
		// Lengths are bucketed to 3s so re-encodes of the same take collide.
		return text.Normalize(it.Artist()) + "\x00" + text.Normalize(it.Title()) + "\x00" + strconv.Itoa(int(it.Length.Seconds())/3)
	}
	groups := map[string][]*library.Item{}
	var order []string
	for _, it := range query.Filter(q, items) {
		if it.Error != "" || it.Title() == "" {
			continue
		}
		k := keyOf(it)
		if groups[k] == nil {
			order = append(order, k)
		}
		groups[k] = append(groups[k], it)
	}
	for _, k := range order {
		if g := groups[k]; len(g) > 1 {
			fmt.Printf("%s - %s\n", g[0].Artist(), g[0].Title())
			for _, it := range g {
				fmt.Printf("  %s  [%s %dkbps]\n", it.Path, it.Format, it.Bitrate)
			}
		}
	}
	return nil
}
