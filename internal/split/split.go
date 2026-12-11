// Package split cuts single-file (image + cue) rips into per-track FLAC files
// with ffmpeg. Cuts are sample-exact, pregaps stay with the previous track,
// and the decoded PCM of the result must hash identically to the source.
package split

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/nizarcan/sleeve/internal/art"
	"github.com/nizarcan/sleeve/internal/fsutil"
	"github.com/nizarcan/sleeve/internal/tidy"
)

type Options struct {
	Root      string // library root; output goes to <Artist>/<Album> (<Year>)
	Dir       string // rip folder, relative to Root or absolute
	Cue       string // cue file inside Dir; empty picks the only one
	Encoding  string
	Artist    string // defaults from the cue sheet
	Album     string
	Year      int
	Strip     *regexp.Regexp // removed from track titles
	Cover     string         // image inside Dir; empty picks the best cover-like one
	Originals string         // source audio and cue move here, outside the library
	DryRun    bool
}

type Result struct {
	Dest   string
	Tracks []string
	PCMMD5 string
}

var sourceExt = map[string]bool{".flac": true, ".wav": true, ".ape": true, ".wv": true, ".tta": true, ".aiff": true, ".aif": true}

func Run(ctx context.Context, o Options) (*Result, error) {
	dir := o.Dir
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(o.Root, dir)
	}
	rel, err := filepath.Rel(o.Root, dir)
	if err != nil || strings.HasPrefix(rel, "..") {
		return nil, fmt.Errorf("%s is not inside the library %s", dir, o.Root)
	}
	if !o.DryRun {
		if o.Originals == "" {
			return nil, errors.New("set split.originals or --originals: the source rip must leave the library")
		}
		for _, bin := range []string{"ffmpeg", "ffprobe"} {
			if _, err := exec.LookPath(bin); err != nil {
				return nil, fmt.Errorf("%s not found in PATH (use the -full image or install ffmpeg)", bin)
			}
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var cues, audio, images []string
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		switch x := strings.ToLower(filepath.Ext(e.Name())); {
		case x == ".cue":
			cues = append(cues, e.Name())
		case sourceExt[x]:
			audio = append(audio, e.Name())
		case x == ".jpg" || x == ".jpeg" || x == ".png" || x == ".webp":
			images = append(images, e.Name())
		}
	}
	cueName := o.Cue
	if cueName == "" {
		if len(cues) != 1 {
			return nil, fmt.Errorf("%d cue sheets in %s; pick one with --cue", len(cues), rel)
		}
		cueName = cues[0]
	}
	raw, err := os.ReadFile(filepath.Join(dir, cueName))
	if err != nil {
		return nil, err
	}
	cue, err := ParseCue(raw, o.Encoding)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cueName, err)
	}

	artist, album, year := first(o.Artist, cue.Performer), first(o.Album, cue.Title), o.Year
	if year == 0 {
		year = cue.Year
	}
	if artist == "" || album == "" {
		return nil, errors.New("cue sheet has no PERFORMER/TITLE; pass --artist and --album")
	}
	files, err := mapFiles(cue.Files, audio)
	if err != nil {
		return nil, err
	}

	folder := album
	if year > 0 {
		folder = fmt.Sprintf("%s (%d)", album, year)
	}
	destRel := tidy.Clean(artist) + "/" + tidy.Clean(folder)
	dest := filepath.Join(o.Root, filepath.FromSlash(destRel))
	if _, err := os.Lstat(dest); err == nil {
		return nil, fmt.Errorf("%s already exists", destRel)
	}

	res := &Result{Dest: destRel}
	names := make([]string, len(cue.Tracks))
	titles := make([]string, len(cue.Tracks))
	for i, t := range cue.Tracks {
		titles[i] = t.Title
		if o.Strip != nil {
			titles[i] = strings.TrimSpace(o.Strip.ReplaceAllString(titles[i], ""))
		}
		names[i] = fmt.Sprintf("%02d - %s.flac", t.Num, tidy.Clean(titles[i]))
		res.Tracks = append(res.Tracks, names[i])
	}
	if o.DryRun {
		return res, nil
	}

	tmp, err := os.MkdirTemp(o.Root, ".sleeve-split-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	probes := map[string]probe{}
	for _, f := range cue.Files {
		p, err := probeFile(ctx, filepath.Join(dir, files[f]))
		if err != nil {
			return nil, err
		}
		if p.rate%75 != 0 {
			return nil, fmt.Errorf("%s: sample rate %d is not a multiple of 75 (cue frames)", files[f], p.rate)
		}
		probes[f] = p
	}

	var outputs []string
	for i, t := range cue.Tracks {
		p := probes[t.File]
		spf := p.rate / 75
		start := 0
		if i > 0 && cue.Tracks[i-1].File == t.File {
			start = t.Frames * spf
		}
		trim := fmt.Sprintf("atrim=start_sample=%d", start)
		if i+1 < len(cue.Tracks) && cue.Tracks[i+1].File == t.File {
			trim += fmt.Sprintf(":end_sample=%d", cue.Tracks[i+1].Frames*spf)
		}
		meta := [][2]string{{"TITLE", titles[i]}, {"ARTIST", first(t.Performer, artist)}, {"ALBUMARTIST", artist},
			{"ALBUM", album}, {"TRACKNUMBER", strconv.Itoa(t.Num)}, {"TRACKTOTAL", strconv.Itoa(len(cue.Tracks))},
			{"DISCNUMBER", "1"}, {"DISCTOTAL", "1"}}
		if year > 0 {
			meta = append(meta, [2]string{"DATE", strconv.Itoa(year)})
		}
		if t.ISRC != "" {
			meta = append(meta, [2]string{"ISRC", t.ISRC})
		}
		if cue.Genre != "" {
			meta = append(meta, [2]string{"GENRE", cue.Genre})
		}
		sampleFmt := "s32"
		if p.bits <= 16 {
			sampleFmt = "s16"
		}
		out := filepath.Join(tmp, names[i])
		args := []string{"-v", "error", "-y", "-i", filepath.Join(dir, files[t.File]), "-map", "0:a", "-map_metadata", "-1",
			"-af", trim + ",asetpts=PTS-STARTPTS", "-c:a", "flac", "-compression_level", "8",
			"-sample_fmt", sampleFmt, "-bits_per_raw_sample", strconv.Itoa(p.bits)}
		for _, m := range meta {
			args = append(args, "-metadata", m[0]+"="+m[1])
		}
		if msg, err := exec.CommandContext(ctx, "ffmpeg", append(args, out)...).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("ffmpeg %s: %v: %s", names[i], err, msg)
		}
		outputs = append(outputs, out)
	}

	var srcPaths []string
	for _, f := range cue.Files {
		srcPaths = append(srcPaths, filepath.Join(dir, files[f]))
	}
	srcMD5, err := pcmMD5(ctx, srcPaths)
	if err != nil {
		return nil, err
	}
	outMD5, err := pcmMD5(ctx, outputs)
	if err != nil {
		return nil, err
	}
	if srcMD5 != outMD5 {
		return nil, fmt.Errorf("verification failed: source PCM %s, tracks %s; nothing changed", srcMD5, outMD5)
	}
	for i, out := range outputs {
		p, err := probeFile(ctx, out)
		if err != nil {
			return nil, err
		}
		if want := probes[cue.Tracks[i].File].bits; p.bits != want {
			return nil, fmt.Errorf("verification failed: %s has %d bits, source %d", names[i], p.bits, want)
		}
	}
	res.PCMMD5 = srcMD5

	if cover := pickCover(dir, o.Cover, images); cover != "" {
		if data, err := os.ReadFile(cover); err == nil {
			if jpg, _, err := art.Prepare(data, 1200, 0, 90); err == nil {
				if err := fsutil.WriteNew(filepath.Join(tmp, "cover.jpg"), jpg, 0o644); err != nil {
					return nil, err
				}
			} else {
				slog.Warn("split cover skipped", "file", cover, "err", err)
			}
		}
	}

	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return nil, err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, dest); err != nil {
		return nil, err
	}

	orig := filepath.Join(o.Originals, rel)
	if err := os.MkdirAll(orig, 0o755); err != nil {
		return res, fmt.Errorf("tracks delivered to %s, but originals stay in place: %w", destRel, err)
	}
	for _, f := range append(sortedValues(files), cueName) {
		if err := os.Rename(filepath.Join(dir, f), filepath.Join(orig, f)); err != nil {
			return res, fmt.Errorf("tracks delivered to %s, but moving originals failed: %w", destRel, err)
		}
	}
	os.Remove(dir) // only if empty; leftovers go with the next tidy
	return res, nil
}

func first(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// mapFiles resolves cue FILE entries to audio files: by name (ignoring case),
// else by sorted order when the counts match (renamed rips).
func mapFiles(cueFiles, audio []string) (map[string]string, error) {
	out := map[string]string{}
	byLower := map[string]string{}
	for _, a := range audio {
		byLower[strings.ToLower(a)] = a
	}
	for _, f := range cueFiles {
		if a, ok := byLower[strings.ToLower(filepath.Base(f))]; ok {
			out[f] = a
		}
	}
	if len(out) == len(cueFiles) {
		return out, nil
	}
	if len(audio) != len(cueFiles) {
		return nil, fmt.Errorf("cue sheet lists %d files but the folder has %d audio files", len(cueFiles), len(audio))
	}
	sorted := append([]string(nil), audio...)
	sort.Strings(sorted)
	for i, f := range cueFiles {
		out[f] = sorted[i]
	}
	return out, nil
}

func sortedValues(m map[string]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range m {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

func pickCover(dir, explicit string, images []string) string {
	if explicit != "" {
		return filepath.Join(dir, explicit)
	}
	best, bestRank := "", 1<<30
	for _, img := range images {
		if r := tidy.CoverRank(img); r >= 0 && r < bestRank {
			best, bestRank = img, r
		}
	}
	if best == "" {
		return ""
	}
	return filepath.Join(dir, best)
}

type probe struct{ rate, bits int }

func probeFile(ctx context.Context, path string) (probe, error) {
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries",
		"stream=sample_rate,bits_per_raw_sample,bits_per_sample", "-of", "default=nw=1", path).Output()
	if err != nil {
		return probe{}, fmt.Errorf("ffprobe %s: %w", filepath.Base(path), err)
	}
	var p probe
	for _, line := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		n, err := strconv.Atoi(v)
		if err != nil || n == 0 {
			continue
		}
		switch k {
		case "sample_rate":
			p.rate = n
		case "bits_per_raw_sample", "bits_per_sample":
			if p.bits == 0 {
				p.bits = n
			}
		}
	}
	if p.rate == 0 || p.bits == 0 {
		return p, fmt.Errorf("ffprobe %s: no sample rate/bit depth", filepath.Base(path))
	}
	return p, nil
}

func pcmMD5(ctx context.Context, paths []string) (string, error) {
	h := md5.New()
	for _, p := range paths {
		cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-i", p, "-map", "0:a", "-c:a", "pcm_s32le", "-f", "s32le", "-")
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return "", err
		}
		if err := cmd.Start(); err != nil {
			return "", err
		}
		if _, err := io.Copy(h, stdout); err != nil {
			return "", err
		}
		if err := cmd.Wait(); err != nil {
			return "", fmt.Errorf("decode %s: %w", filepath.Base(p), err)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
