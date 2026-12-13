// Package split cuts single-file (image + cue) rips into per-track FLAC files
// with ffmpeg. Cuts are sample-exact, pregaps stay with the previous track,
// and the decoded PCM of the result must hash identically to the source.
package split

import (
	"bytes"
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
	"sync"

	"github.com/nizarcan/sleeve/internal/art"
	"github.com/nizarcan/sleeve/internal/config"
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

	// Optional art settings; zero values use sensible defaults.
	ArtMaxWidth int
	ArtMinWidth int
	ArtQuality  int
	ArtFilename string
}

type Result struct {
	Dest   string
	Tracks []string
	PCMMD5 string
}

var sourceExt = map[string]bool{".flac": true, ".wav": true, ".ape": true, ".wv": true, ".tta": true, ".aiff": true, ".aif": true}

func isInside(root, target string) (string, bool) {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	if err != nil {
		return "", false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

func Run(ctx context.Context, o Options) (*Result, error) {
	dir := o.Dir
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(o.Root, dir)
	}
	rel, ok := isInside(o.Root, dir)
	if !ok {
		return nil, fmt.Errorf("%s is not inside the library %s", dir, o.Root)
	}
	if !o.DryRun {
		if o.Originals == "" {
			return nil, errors.New("set split.originals or --originals: the source rip must leave the library")
		}
		origAbs := o.Originals
		if !filepath.IsAbs(origAbs) {
			if abs, err := filepath.Abs(origAbs); err == nil {
				origAbs = abs
			}
		}
		rootAbs := o.Root
		if !filepath.IsAbs(rootAbs) {
			if abs, err := filepath.Abs(rootAbs); err == nil {
				rootAbs = abs
			}
		}
		if _, inside := isInside(rootAbs, origAbs); inside {
			return nil, fmt.Errorf("originals directory %s must be outside the library %s", o.Originals, o.Root)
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
		case config.IsImageExt(x):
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
		if p.bits > 24 {
			return nil, fmt.Errorf("%s: bit depth %d exceeds FLAC maximum (24-bit)", files[f], p.bits)
		}
		probes[f] = p
	}

	// Single-pass streaming split: decode each source file once to s32le PCM,
	// hash it in-flight for srcMD5, and slice sample-exact byte ranges into
	// per-track FLAC encoders (compressing in parallel as each slice finishes).
	srcHash := md5.New()
	outputs := make([]string, len(cue.Tracks))
	tracksByFile := map[string][]int{}
	for i, t := range cue.Tracks {
		tracksByFile[t.File] = append(tracksByFile[t.File], i)
	}

	var (
		encWG  sync.WaitGroup
		encMu  sync.Mutex
		encErr error
	)
	recordEncErr := func(err error) {
		if err == nil {
			return
		}
		encMu.Lock()
		if encErr == nil {
			encErr = err
		}
		encMu.Unlock()
	}

	for _, f := range cue.Files {
		p := probes[f]
		spf := p.rate / 75
		frameBytes := int64(p.channels) * 4 // pcm_s32le = 4 bytes per channel per sample
		srcPath := filepath.Join(dir, files[f])

		dec := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-i", srcPath, "-map", "0:a", "-c:a", "pcm_s32le", "-f", "s32le", "-")
		var decStderr bytes.Buffer
		dec.Stderr = &decStderr
		decOut, err := dec.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := dec.Start(); err != nil {
			return nil, err
		}
		tee := io.TeeReader(decOut, srcHash)

		idxs := tracksByFile[f]
		var streamErr error
		prevFrame := 0
		for pos, idx := range idxs {
			t := cue.Tracks[idx]
			meta := [][2]string{
				{"TITLE", titles[idx]},
				{"ARTIST", first(t.Performer, artist)},
				{"ALBUMARTIST", artist},
				{"ALBUM", album},
				{"TRACKNUMBER", strconv.Itoa(t.Num)},
				{"TRACKTOTAL", strconv.Itoa(len(cue.Tracks))},
				{"DISCNUMBER", "1"},
				{"DISCTOTAL", "1"},
			}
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
			out := filepath.Join(tmp, names[idx])
			outputs[idx] = out
			args := []string{
				"-v", "error", "-y",
				"-f", "s32le", "-ar", strconv.Itoa(p.rate), "-ac", strconv.Itoa(p.channels),
				"-i", "pipe:0",
				"-map_metadata", "-1",
				"-c:a", "flac", "-compression_level", "8",
				"-sample_fmt", sampleFmt, "-bits_per_raw_sample", strconv.Itoa(p.bits),
			}
			for _, m := range meta {
				args = append(args, "-metadata", m[0]+"="+m[1])
			}
			args = append(args, out)

			enc := exec.CommandContext(ctx, "ffmpeg", args...)
			var encStderr bytes.Buffer
			enc.Stderr = &encStderr
			encIn, err := enc.StdinPipe()
			if err != nil {
				streamErr = err
				break
			}
			if err := enc.Start(); err != nil {
				streamErr = err
				break
			}

			var copyErr error
			if pos+1 < len(idxs) {
				nextFrame := cue.Tracks[idxs[pos+1]].Frames
				if nextFrame < prevFrame {
					encIn.Close()
					_ = enc.Wait()
					streamErr = fmt.Errorf("track %d INDEX 01 precedes previous track", cue.Tracks[idxs[pos+1]].Num)
					break
				}
				nBytes := int64(nextFrame-prevFrame) * int64(spf) * frameBytes
				prevFrame = nextFrame
				_, copyErr = io.CopyN(encIn, tee, nBytes)
			} else {
				_, copyErr = io.Copy(encIn, tee)
			}
			closeErr := encIn.Close()

			name := names[idx]
			encWG.Add(1)
			go func() {
				defer encWG.Done()
				if err := enc.Wait(); err != nil {
					recordEncErr(fmt.Errorf("ffmpeg %s: %w: %s", name, err, strings.TrimSpace(encStderr.String())))
				}
			}()
			if copyErr != nil {
				streamErr = fmt.Errorf("stream %s: %w", name, copyErr)
				break
			}
			if closeErr != nil {
				streamErr = fmt.Errorf("close %s: %w", name, closeErr)
				break
			}
		}
		if len(idxs) == 0 {
			// File listed in cue with no audio tracks: still hash for consistency.
			_, streamErr = io.Copy(io.Discard, tee)
		}
		if streamErr != nil {
			_, _ = io.Copy(io.Discard, decOut)
			_ = dec.Wait()
			encWG.Wait()
			return nil, streamErr
		}
		if err := dec.Wait(); err != nil {
			encWG.Wait()
			return nil, fmt.Errorf("decode %s: %w: %s", files[f], err, strings.TrimSpace(decStderr.String()))
		}
	}
	encWG.Wait()
	if encErr != nil {
		return nil, encErr
	}

	srcMD5 := hex.EncodeToString(srcHash.Sum(nil))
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
		maxW := o.ArtMaxWidth
		if maxW == 0 {
			maxW = 1200
		}
		quality := o.ArtQuality
		if quality == 0 {
			quality = 90
		}
		coverName := o.ArtFilename
		if coverName == "" {
			coverName = "cover.jpg"
		}
		if data, err := os.ReadFile(cover); err == nil {
			if jpg, _, err := art.Prepare(data, maxW, o.ArtMinWidth, quality); err == nil {
				if err := fsutil.WriteNew(filepath.Join(tmp, coverName), jpg, 0o644); err != nil {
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
		if err := fsutil.MoveFile(filepath.Join(dir, f), filepath.Join(orig, f)); err != nil {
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

type probe struct{ rate, bits, channels int }

func probeFile(ctx context.Context, path string) (probe, error) {
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries",
		"stream=sample_rate,bits_per_raw_sample,bits_per_sample,channels", "-of", "default=nw=1", path).Output()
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
		case "channels":
			p.channels = n
		case "bits_per_raw_sample", "bits_per_sample":
			if p.bits == 0 {
				p.bits = n
			}
		}
	}
	if p.rate == 0 || p.bits == 0 || p.channels == 0 {
		return p, fmt.Errorf("ffprobe %s: missing sample rate/bit depth/channels (%+v)", filepath.Base(path), p)
	}
	return p, nil
}

func pcmMD5(ctx context.Context, paths []string) (string, error) {
	h := md5.New()
	for _, p := range paths {
		cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-i", p, "-map", "0:a", "-c:a", "pcm_s32le", "-f", "s32le", "-")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return "", err
		}
		if err := cmd.Start(); err != nil {
			return "", err
		}
		_, copyErr := io.Copy(h, stdout)
		waitErr := cmd.Wait()
		if copyErr != nil {
			return "", fmt.Errorf("decode %s: %w", filepath.Base(p), copyErr)
		}
		if waitErr != nil {
			return "", fmt.Errorf("decode %s: %w: %s", filepath.Base(p), waitErr, strings.TrimSpace(stderr.String()))
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
