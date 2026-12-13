package main

import (
	"bufio"
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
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
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	bw := bufio.NewWriter(os.Stdout)
	defer bw.Flush()
	if *albumsMode {
		q, err := query.Parse(fs.Args(), albumDefaults...)
		if err != nil {
			return err
		}
		_, albums, err := a.load()
		if err != nil {
			return err
		}
		f := *format
		if f == "" {
			f = "$albumartist - $album ($year)"
		}
		for _, al := range query.Filter(q, albums) {
			fmt.Fprintln(bw, os.Expand(f, al.Field))
		}
		return bw.Flush()
	}
	q, err := query.Parse(fs.Args(), itemDefaults...)
	if err != nil {
		return err
	}
	items, err := a.db.Items()
	if err != nil {
		return err
	}
	f := *format
	if f == "" {
		f = "$artist - $album - $title"
	}
	for _, it := range query.Filter(q, items) {
		fmt.Fprintln(bw, os.Expand(f, it.Field))
	}
	return bw.Flush()
}

func cmdStats(_ context.Context, a *app, args []string) error {
	fs := flags("stats")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	q, err := query.Parse(fs.Args(), itemDefaults...)
	if err != nil {
		return err
	}
	items, err := a.db.Items()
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
	artCounts := map[string]int{}
	for _, al := range albums {
		artCounts[orNone(states[[2]string{al.Dir, al.Key}].ArtStatus)]++
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "tracks\t%d\n", len(items))
	fmt.Fprintf(w, "albums\t%d\n", len(albums))
	fmt.Fprintf(w, "album artists\t%d\n", len(artists))
	fmt.Fprintf(w, "size\t%.1f GiB\n", float64(size)/(1<<30))
	fmt.Fprintf(w, "length\t%s\n", length.Round(time.Minute))
	fmt.Fprintf(w, "unreadable\t%d\n", unreadable)
	fmt.Fprintf(w, "formats\t%s\n", counts(formats))
	fmt.Fprintf(w, "art\t%s\n", counts(artCounts))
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
	keys := slices.SortedFunc(maps.Keys(m), func(a, b string) int {
		if c := cmp.Compare(m[b], m[a]); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%d", k, m[k])
	}
	return strings.Join(parts, " ")
}

const (
	maxReasonableDiscs  = 100
	maxReasonableTracks = 999
)

func cmdMissing(_ context.Context, a *app, args []string) error {
	fs := flags("missing")
	if err := parseFlags(fs, args); err != nil {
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
		if gaps := missingGaps(al); len(gaps) > 0 {
			fmt.Printf("%s - %s: missing %s\n", al.AlbumArtist, al.Name, strings.Join(gaps, ", "))
		}
	}
	return nil
}

func missingGaps(al *library.Album) []string {
	type disc struct {
		total int
		have  map[int]bool
	}
	discs := map[int]*disc{}
	discTotal := 0
	maxDisc := 0
	for _, it := range al.Items {
		d, dt := it.Disc()
		n, t := it.Track()
		if discs[d] == nil {
			discs[d] = &disc{have: map[int]bool{}}
		}
		if n > 0 && n <= maxReasonableTracks {
			discs[d].have[n] = true
		}
		if t > 0 && t <= maxReasonableTracks {
			discs[d].total = max(discs[d].total, t)
		}
		if d > 0 && d <= maxReasonableDiscs {
			maxDisc = max(maxDisc, d)
		}
		if dt > 0 && dt <= maxReasonableDiscs {
			discTotal = max(discTotal, dt)
		}
	}
	topDisc := max(maxDisc, discTotal)
	nums := slices.Sorted(maps.Keys(discs))
	multiDisc := len(nums) > 1 || topDisc > 1

	var gaps []string
	// Report completely missing numbered discs (e.g. disc 2 absent between 1 and 3).
	if multiDisc {
		for d := 1; d <= topDisc; d++ {
			if discs[d] == nil {
				gaps = append(gaps, fmt.Sprintf("disc %d", d))
			}
		}
	}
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
			if multiDisc {
				gaps = append(gaps, fmt.Sprintf("%d-%d", d, n))
			} else {
				gaps = append(gaps, strconv.Itoa(n))
			}
		}
	}
	return gaps
}

func cmdDupes(_ context.Context, a *app, args []string) error {
	fs := flags("dupes")
	albumsMode := fs.Bool("a", false, "duplicate albums (same album artist and title in several folders)")
	keys := fs.String("k", "", "comma-separated key fields (default mb_trackid, else artist,title,length)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *albumsMode {
		q, err := query.Parse(fs.Args(), albumDefaults...)
		if err != nil {
			return err
		}
		_, albums, err := a.load()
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
	items, err := a.db.Items()
	if err != nil {
		return err
	}
	dupes := findDuplicateItems(query.Filter(q, items), *keys)
	for _, g := range dupes {
		fmt.Printf("%s - %s\n", g[0].Artist(), g[0].Title())
		for _, it := range g {
			fmt.Printf("  %s  [%s %dkbps]\n", it.Path, it.Format, it.Bitrate)
		}
	}
	return nil
}

// findDuplicateItems groups duplicate tracks. In default mode it matches by
// MusicBrainz track ID when present, else by normalized (artist, title) with
// lengths clustered within 3 seconds (avoiding fixed bucket boundary misses).
func findDuplicateItems(items []*library.Item, customKeys string) [][]*library.Item {
	if customKeys != "" {
		fields := strings.Split(customKeys, ",")
		for i := range fields {
			fields[i] = strings.TrimSpace(fields[i])
		}
		groups := map[string][]*library.Item{}
		var order []string
		for _, it := range items {
			if it.Error != "" {
				continue
			}
			parts := make([]string, len(fields))
			for i, f := range fields {
				parts[i] = text.Normalize(it.Field(f))
			}
			k := strings.Join(parts, "\x00")
			if groups[k] == nil {
				order = append(order, k)
			}
			groups[k] = append(groups[k], it)
		}
		var out [][]*library.Item
		for _, k := range order {
			if len(groups[k]) > 1 {
				out = append(out, groups[k])
			}
		}
		return out
	}

	mbGroups := map[string][]*library.Item{}
	nameGroups := map[string][]*library.Item{}
	var order []string
	seenOrder := map[string]bool{}
	for _, it := range items {
		if it.Error != "" || it.Title() == "" {
			continue
		}
		if id := it.Field("mb_trackid"); id != "" {
			k := "mb:" + id
			if !seenOrder[k] {
				seenOrder[k] = true
				order = append(order, k)
			}
			mbGroups[k] = append(mbGroups[k], it)
			continue
		}
		k := "nt:" + text.Normalize(it.Artist()) + "\x00" + text.Normalize(it.Title())
		if !seenOrder[k] {
			seenOrder[k] = true
			order = append(order, k)
		}
		nameGroups[k] = append(nameGroups[k], it)
	}

	const lengthTolerance = 3 * time.Second
	var out [][]*library.Item
	for _, k := range order {
		if g, ok := mbGroups[k]; ok {
			if len(g) > 1 {
				out = append(out, g)
			}
			continue
		}
		g := slices.Clone(nameGroups[k])
		if len(g) < 2 {
			continue
		}
		slices.SortStableFunc(g, func(a, b *library.Item) int { return cmp.Compare(a.Length, b.Length) })
		cluster := []*library.Item{g[0]}
		for _, it := range g[1:] {
			if it.Length-cluster[len(cluster)-1].Length <= lengthTolerance {
				cluster = append(cluster, it)
			} else {
				if len(cluster) > 1 {
					out = append(out, cluster)
				}
				cluster = []*library.Item{it}
			}
		}
		if len(cluster) > 1 {
			out = append(out, cluster)
		}
	}
	return out
}
