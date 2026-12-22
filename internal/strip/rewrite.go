package strip

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"go.senan.xyz/taglib"
)

type rewriteOutcome struct {
	changed    bool
	images     int
	imageBytes int64
	reclaimed  int64
}

type trackArtInfo struct {
	count      int
	imageBytes int64
}

// trackArtStats inspects actual embedded artwork on disk. For FLAC it also
// parses any nonstandard leading ID3v2 prefix so APIC/PIC frames TagLib does
// not report as FLAC images are counted and removed.
func trackArtStats(path string, props taglib.Properties) (trackArtInfo, error) {
	var info trackArtInfo
	if props.Format == "flac" {
		f, err := os.Open(path)
		if err != nil {
			return info, err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return info, err
		}
		prefix, err := planID3Prefix(f, st.Size(), false)
		if err != nil {
			return info, err
		}
		info.count = prefix.artFrames
		info.imageBytes = prefix.imageBytes
	}
	for i := range len(props.Images) {
		img, err := taglib.ReadImageOptions(path, i)
		if err != nil {
			return info, fmt.Errorf("read image %d: %w", i, err)
		}
		info.count++
		info.imageBytes += int64(len(img))
	}
	return info, nil
}

// firstEmbeddedImage returns the first embedded image bytes, including APIC
// artwork inside a leading ID3v2 prefix on FLAC files.
func firstEmbeddedImage(path, format string) ([]byte, error) {
	if format != "flac" {
		return taglib.ReadImage(path)
	}
	var nativeErr error
	if img, err := taglib.ReadImage(path); err == nil && len(img) > 0 {
		return img, nil
	} else {
		nativeErr = err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	prefix, err := planID3Prefix(f, st.Size(), false)
	if err != nil {
		return nil, err
	}
	if len(prefix.artRefs) > 0 {
		ref := prefix.artRefs[0]
		if ref.length <= 0 {
			return nil, nil
		}
		buf := make([]byte, ref.length)
		if _, err := f.ReadAt(buf, ref.offset); err != nil {
			return nil, fmt.Errorf("read ID3v2 artwork: %w", err)
		}
		return buf, nil
	}
	if nativeErr != nil {
		return nil, nativeErr
	}
	return nil, nil
}

// rewriteTrack compacts one audio file's metadata. With removeArt it removes
// embedded artwork and any metadata padding, and counts the embedded image
// payload bytes separately from the total file-size reduction. Without
// removeArt it only removes metadata padding/free space and refuses files that
// still have embedded images. Dry-run computes the exact predicted file size
// without writing anything.
func rewriteTrack(path string, dryRun, removeArt bool) (rewriteOutcome, error) {
	props, err := taglib.ReadProperties(path)
	if err != nil {
		return rewriteOutcome{}, fmt.Errorf("read properties: %w", err)
	}
	if strings.EqualFold(filepath.Ext(path), ".flac") && props.Format != "flac" {
		return rewriteOutcome{}, fmt.Errorf("file has .flac extension but format %q; refusing to modify malformed FLAC", props.Format)
	}
	art, err := trackArtStats(path, props)
	if err != nil {
		return rewriteOutcome{}, fmt.Errorf("inspect artwork: %w", err)
	}
	if removeArt {
		if art.count == 0 {
			return rewriteOutcome{}, nil
		}
	} else if art.count != 0 {
		return rewriteOutcome{}, fmt.Errorf("track has %d embedded images; refusing padding-only rewrite", art.count)
	}

	beforeInfo, err := os.Stat(path)
	if err != nil {
		return rewriteOutcome{}, err
	}
	beforeTags, err := taglib.ReadTags(path)
	if err != nil {
		return rewriteOutcome{}, fmt.Errorf("read tags before: %w", err)
	}

	var (
		predictedSize int64
		reclaimed     int64
		write         func(io.Writer) error
	)
	switch props.Format {
	case "flac":
		p, err := planFLAC(path, removeArt)
		if err != nil {
			return rewriteOutcome{}, err
		}
		predictedSize, reclaimed, write = p.newSize, p.reclaimed, p.writeSource
	case "mpeg":
		p, err := planID3(path, removeArt)
		if err != nil {
			return rewriteOutcome{}, err
		}
		predictedSize, reclaimed, write = p.newSize, p.reclaimed, p.writeSource
	case "mp4":
		p, err := planMP4(path, removeArt)
		if err != nil {
			return rewriteOutcome{}, err
		}
		predictedSize, reclaimed, write = p.newSize, p.reclaimed, p.writeSource
	default:
		return rewriteOutcome{}, fmt.Errorf("unsupported format %q for metadata compaction; file left untouched", props.Format)
	}

	if reclaimed <= 0 || predictedSize >= beforeInfo.Size() {
		if removeArt {
			return rewriteOutcome{}, errors.New("no embedded artwork metadata was removed; file left untouched")
		}
		return rewriteOutcome{}, nil
	}
	if beforeInfo.Size()-predictedSize != reclaimed {
		return rewriteOutcome{}, fmt.Errorf("internal compact size mismatch: predicted %d bytes reclaimed, size agrees on %d",
			reclaimed, beforeInfo.Size()-predictedSize)
	}

	out := rewriteOutcome{changed: true, reclaimed: reclaimed}
	if removeArt {
		out.images = art.count
		out.imageBytes = art.imageBytes
	}
	if dryRun {
		return out, nil
	}

	verify := func(temp string) error {
		afterTags, err := taglib.ReadTags(temp)
		if err != nil {
			return fmt.Errorf("read tags after: %w", err)
		}
		if !sameTags(beforeTags, afterTags) {
			return errors.New("tags changed after metadata compaction")
		}
		afterProps, err := taglib.ReadProperties(temp)
		if err != nil {
			return fmt.Errorf("read properties after: %w", err)
		}
		if len(afterProps.Images) != 0 {
			return fmt.Errorf("%d embedded images remain after compaction", len(afterProps.Images))
		}
		if props.Format == "flac" {
			f, err := os.Open(temp)
			if err != nil {
				return err
			}
			defer f.Close()
			st, err := f.Stat()
			if err != nil {
				return err
			}
			prefix, err := planID3Prefix(f, st.Size(), false)
			if err != nil {
				return fmt.Errorf("verify ID3v2 prefix: %w", err)
			}
			if prefix.artFrames != 0 {
				return fmt.Errorf("%d embedded ID3v2 artwork frame(s) remain after compaction", prefix.artFrames)
			}
		}
		return nil
	}
	newSize, err := atomicRewrite(path, write, verify)
	if err != nil {
		return rewriteOutcome{}, err
	}
	actual := beforeInfo.Size() - newSize
	if actual != reclaimed {
		return out, fmt.Errorf("metadata compaction reclaimed %d bytes, expected %d", actual, reclaimed)
	}
	out.reclaimed = actual
	return out, nil
}

// syncEvery bounds dirty page cache accumulated by a rewrite (8 MiB per
// worker). Without periodic syncing, a few large concurrent rewrites can
// exhaust a small container memory cgroup before the final fsync.
const syncEvery = 8 << 20

type syncingWriter struct {
	f     *os.File
	since int64
}

func (w *syncingWriter) Write(p []byte) (int, error) {
	n, err := w.f.Write(p)
	if err != nil {
		return n, err
	}
	w.since += int64(n)
	if w.since >= syncEvery {
		if err := w.f.Sync(); err != nil {
			return n, err
		}
		w.since = 0
	}
	return n, nil
}

// atomicRewrite writes a complete replacement file through a temp file in the
// same directory, preserving permissions/ownership where practical, verifying
// the temp file, fsyncing, and renaming over path.
func atomicRewrite(path string, write func(io.Writer) error, verify func(temp string) error) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	ext := filepath.Ext(base)
	pattern := "." + strings.TrimSuffix(base, ext) + ".sleeve-*" + ext
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return 0, err
	}
	temp := f.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(temp)
		}
	}()

	bw := bufio.NewWriterSize(&syncingWriter{f: f}, 256<<10)
	if err := write(bw); err != nil {
		f.Close()
		return 0, err
	}
	if err := bw.Flush(); err != nil {
		f.Close()
		return 0, err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		_ = f.Chown(int(st.Uid), int(st.Gid))
	}
	perm := info.Mode().Perm()
	if m := info.Mode(); m&os.ModeSetuid != 0 {
		perm |= os.ModeSetuid
	}
	if m := info.Mode(); m&os.ModeSetgid != 0 {
		perm |= os.ModeSetgid
	}
	if m := info.Mode(); m&os.ModeSticky != 0 {
		perm |= os.ModeSticky
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return 0, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return 0, err
	}
	newInfo, err := f.Stat()
	if err != nil {
		f.Close()
		return 0, err
	}
	newSize := newInfo.Size()
	if err := f.Close(); err != nil {
		return 0, err
	}
	if verify != nil {
		if err := verify(temp); err != nil {
			return 0, fmt.Errorf("verify temporary file: %w", err)
		}
	}
	if err := os.Rename(temp, path); err != nil {
		return 0, err
	}
	keep = true
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return newSize, nil
}
