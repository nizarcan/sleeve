package strip

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
)

// MP4/M4A support: remove covr artwork and free/skip padding from moov/meta
// while preserving all other boxes and mdat payload bytes byte-for-byte,
// adjusting stco/co64 chunk offsets for any shift in mdat position.

var mp4ContainerTypes = map[string]bool{
	"moov": true, "trak": true, "mdia": true, "minf": true, "stbl": true,
	"edts": true, "dinf": true, "udta": true, "ilst": true, "mvex": true,
	"moof": true, "traf": true, "----": true,
}

type mp4BoxHeader struct {
	typ    string
	size   int64 // total box size including header
	hdrLen int
}

type mp4ChildBox struct {
	hdr mp4BoxHeader
	raw []byte
}

type mp4TopBox struct {
	hdr   mp4BoxHeader
	start int64
}

type mp4TopPlan struct {
	box         mp4TopBox
	remove      bool
	replacement []byte // non-nil when rewritten (moov)
}

type mp4Plan struct {
	path      string
	fileSize  int64
	top       []mp4TopPlan
	newSize   int64
	reclaimed int64
	covr      int
}

type mdatShift struct {
	oldStart int64
	oldEnd   int64
	delta    int64
}

type mp4Stats struct {
	covr         int
	free         int
	removedBytes int64
}

func parseMP4Header(data []byte) (mp4BoxHeader, error) {
	if len(data) < 8 {
		return mp4BoxHeader{}, fmt.Errorf("truncated MP4 box header")
	}
	sz32 := binary.BigEndian.Uint32(data[0:4])
	typ := string(data[4:8])
	hdrLen := 8
	size := int64(sz32)
	switch sz32 {
	case 0:
		size = int64(len(data))
	case 1:
		if len(data) < 16 {
			return mp4BoxHeader{}, fmt.Errorf("truncated 64-bit MP4 box header")
		}
		u := binary.BigEndian.Uint64(data[8:16])
		if u > math.MaxInt64 {
			return mp4BoxHeader{}, fmt.Errorf("MP4 box %q too large", typ)
		}
		size = int64(u)
		hdrLen = 16
	}
	if size < int64(hdrLen) || size > int64(len(data)) {
		return mp4BoxHeader{}, fmt.Errorf("invalid MP4 box %q size %d", typ, size)
	}
	return mp4BoxHeader{typ: typ, size: size, hdrLen: hdrLen}, nil
}

func parseMP4BoxList(data []byte) ([]mp4ChildBox, error) {
	var out []mp4ChildBox
	off := 0
	for off < len(data) {
		if len(data)-off < 8 {
			return nil, fmt.Errorf("truncated MP4 box at offset %d", off)
		}
		hdr, err := parseMP4Header(data[off:])
		if err != nil {
			return nil, err
		}
		if hdr.size < int64(hdr.hdrLen) || int64(off)+hdr.size > int64(len(data)) {
			return nil, fmt.Errorf("MP4 box %q exceeds parent at offset %d", hdr.typ, off)
		}
		out = append(out, mp4ChildBox{hdr: hdr, raw: data[off : off+int(hdr.size)]})
		off += int(hdr.size)
	}
	return out, nil
}

func parseMetaChildren(payload []byte) (int, []mp4ChildBox, error) {
	if len(payload) >= 4 {
		if children, err := parseMP4BoxList(payload[4:]); err == nil {
			return 4, children, nil
		}
	}
	if len(payload) >= 8 {
		if children, err := parseMP4BoxList(payload); err == nil {
			return 0, children, nil
		}
	}
	if len(payload) == 4 {
		return 4, nil, nil
	}
	if len(payload) == 0 {
		return 0, nil, nil
	}
	return 0, nil, fmt.Errorf("malformed MP4 meta box")
}

func rebuildMP4Box(typ string, hdrLen int, payload []byte) ([]byte, error) {
	if hdrLen != 8 && hdrLen != 16 {
		return nil, fmt.Errorf("unsupported MP4 box header size %d", hdrLen)
	}
	total := int64(len(payload)) + int64(hdrLen)
	if hdrLen == 8 && total > math.MaxUint32 {
		return nil, fmt.Errorf("MP4 box %q too large for 32-bit header", typ)
	}
	out := make([]byte, 0, total)
	if hdrLen == 16 {
		var h [16]byte
		binary.BigEndian.PutUint32(h[0:4], 1)
		copy(h[4:8], typ)
		binary.BigEndian.PutUint64(h[8:16], uint64(total))
		out = append(out, h[:]...)
	} else {
		var h [8]byte
		binary.BigEndian.PutUint32(h[0:4], uint32(total))
		copy(h[4:8], typ)
		out = append(out, h[:]...)
	}
	out = append(out, payload...)
	return out, nil
}

func transformMP4Box(box []byte, removeArt bool, stats *mp4Stats) ([]byte, error) {
	hdr, err := parseMP4Header(box)
	if err != nil {
		return nil, err
	}
	if hdr.size != int64(len(box)) {
		return nil, fmt.Errorf("MP4 box %q size mismatch", hdr.typ)
	}
	switch {
	case hdr.typ == "free" || hdr.typ == "skip":
		stats.free++
		stats.removedBytes += int64(len(box))
		return nil, nil
	case hdr.typ == "covr":
		if !removeArt && len(box) > hdr.hdrLen {
			return nil, fmt.Errorf("unexpected non-empty covr box on track without embedded images")
		}
		stats.covr++
		stats.removedBytes += int64(len(box))
		return nil, nil
	case hdr.typ == "meta":
		prefixLen, children, err := parseMetaChildren(box[hdr.hdrLen:])
		if err != nil {
			return nil, err
		}
		payload := make([]byte, 0, len(box)-hdr.hdrLen)
		payload = append(payload, box[hdr.hdrLen:hdr.hdrLen+prefixLen]...)
		for _, ch := range children {
			nb, err := transformMP4Box(ch.raw, removeArt, stats)
			if err != nil {
				return nil, err
			}
			if nb != nil {
				payload = append(payload, nb...)
			}
		}
		return rebuildMP4Box(hdr.typ, hdr.hdrLen, payload)
	case mp4ContainerTypes[hdr.typ]:
		children, err := parseMP4BoxList(box[hdr.hdrLen:])
		if err != nil {
			return nil, fmt.Errorf("MP4 %s: %w", hdr.typ, err)
		}
		payload := make([]byte, 0, len(box)-hdr.hdrLen)
		for _, ch := range children {
			nb, err := transformMP4Box(ch.raw, removeArt, stats)
			if err != nil {
				return nil, err
			}
			if nb != nil {
				payload = append(payload, nb...)
			}
		}
		return rebuildMP4Box(hdr.typ, hdr.hdrLen, payload)
	default:
		return box, nil
	}
}

func readMP4TopBoxHeader(f *os.File, off, fileSize int64) (mp4TopBox, error) {
	if off+8 > fileSize {
		return mp4TopBox{}, fmt.Errorf("truncated MP4 top-level box at offset %d", off)
	}
	var buf [16]byte
	if _, err := f.ReadAt(buf[:8], off); err != nil {
		return mp4TopBox{}, err
	}
	sz32 := binary.BigEndian.Uint32(buf[0:4])
	typ := string(buf[4:8])
	hdrLen := 8
	size := int64(sz32)
	switch sz32 {
	case 0:
		size = fileSize - off
	case 1:
		if off+16 > fileSize {
			return mp4TopBox{}, fmt.Errorf("truncated 64-bit MP4 top-level box at offset %d", off)
		}
		if _, err := f.ReadAt(buf[8:16], off+8); err != nil {
			return mp4TopBox{}, err
		}
		u := binary.BigEndian.Uint64(buf[8:16])
		if u > math.MaxInt64 {
			return mp4TopBox{}, fmt.Errorf("MP4 box %q too large", typ)
		}
		size = int64(u)
		hdrLen = 16
	}
	if size < int64(hdrLen) || off+size > fileSize {
		return mp4TopBox{}, fmt.Errorf("invalid MP4 top-level box %q size %d", typ, size)
	}
	return mp4TopBox{hdr: mp4BoxHeader{typ: typ, size: size, hdrLen: hdrLen}, start: off}, nil
}

func planMP4(path string, removeArt bool) (*mp4Plan, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	fileSize := info.Size()
	var boxes []mp4TopBox
	for off := int64(0); off < fileSize; {
		b, err := readMP4TopBoxHeader(f, off, fileSize)
		if err != nil {
			return nil, err
		}
		boxes = append(boxes, b)
		off += b.hdr.size
	}
	if len(boxes) == 0 {
		return nil, fmt.Errorf("empty MP4 file")
	}
	for _, b := range boxes {
		switch b.hdr.typ {
		case "moof", "sidx", "mfra":
			return nil, fmt.Errorf("unsupported fragmented/indexed MP4 layout (%s box)", b.hdr.typ)
		}
	}

	var stats mp4Stats
	var top []mp4TopPlan
	moovCount := 0
	for _, b := range boxes {
		switch b.hdr.typ {
		case "free", "skip":
			stats.free++
			stats.removedBytes += b.hdr.size
			top = append(top, mp4TopPlan{box: b, remove: true})
		case "moov":
			moovCount++
			if b.hdr.size > int64(math.MaxInt) {
				return nil, fmt.Errorf("moov box too large")
			}
			raw := make([]byte, int(b.hdr.size))
			if _, err := f.ReadAt(raw, b.start); err != nil {
				return nil, fmt.Errorf("read moov: %w", err)
			}
			fragmented, err := mp4BoxContains(raw, "mvex")
			if err != nil {
				return nil, err
			}
			if fragmented {
				return nil, fmt.Errorf("unsupported fragmented MP4 layout (mvex box)")
			}
			newMoov, err := transformMP4Box(raw, removeArt, &stats)
			if err != nil {
				return nil, err
			}
			top = append(top, mp4TopPlan{box: b, replacement: newMoov})
		default:
			top = append(top, mp4TopPlan{box: b})
		}
	}
	if moovCount == 0 {
		return nil, fmt.Errorf("MP4 file has no moov box")
	}
	if moovCount > 1 {
		return nil, fmt.Errorf("MP4 file has multiple moov boxes")
	}
	if removeArt && stats.covr == 0 {
		return nil, fmt.Errorf("no MP4 covr artwork box found")
	}

	var newStart int64
	var mdats []mdatShift
	for i := range top {
		tp := &top[i]
		if tp.remove {
			continue
		}
		boxSize := tp.box.hdr.size
		if tp.replacement != nil {
			boxSize = int64(len(tp.replacement))
		}
		if tp.box.hdr.typ == "mdat" {
			oldStart := tp.box.start + int64(tp.box.hdr.hdrLen)
			oldEnd := tp.box.start + tp.box.hdr.size
			newStartPayload := newStart + int64(tp.box.hdr.hdrLen)
			mdats = append(mdats, mdatShift{
				oldStart: oldStart,
				oldEnd:   oldEnd,
				delta:    newStartPayload - oldStart,
			})
		}
		newStart += boxSize
	}

	// Locate the rewritten moov and patch its chunk-offset tables for the new
	// mdat positions. Patching changes values only, never box sizes.
	for i := range top {
		tp := &top[i]
		if tp.replacement != nil && tp.box.hdr.typ == "moov" {
			if err := patchMP4ChunkOffsets(tp.replacement, mdats); err != nil {
				return nil, err
			}
		}
	}

	return &mp4Plan{
		path:      path,
		fileSize:  fileSize,
		top:       top,
		newSize:   newStart,
		reclaimed: fileSize - newStart,
		covr:      stats.covr,
	}, nil
}

func patchMP4ChunkOffsets(moov []byte, mdats []mdatShift) error {
	return patchMP4Box(moov, mdats)
}

func mp4BoxContains(box []byte, target string) (bool, error) {
	hdr, err := parseMP4Header(box)
	if err != nil {
		return false, err
	}
	if hdr.size != int64(len(box)) {
		return false, fmt.Errorf("MP4 box %q size mismatch", hdr.typ)
	}
	if hdr.typ == target {
		return true, nil
	}
	payload := box[hdr.hdrLen:]
	if hdr.typ == "meta" {
		_, children, err := parseMetaChildren(payload)
		if err != nil {
			return false, err
		}
		for _, ch := range children {
			ok, err := mp4BoxContains(ch.raw, target)
			if err != nil || ok {
				return ok, err
			}
		}
		return false, nil
	}
	if mp4ContainerTypes[hdr.typ] {
		children, err := parseMP4BoxList(payload)
		if err != nil {
			return false, err
		}
		for _, ch := range children {
			ok, err := mp4BoxContains(ch.raw, target)
			if err != nil || ok {
				return ok, err
			}
		}
	}
	return false, nil
}

func patchMP4Box(box []byte, mdats []mdatShift) error {
	hdr, err := parseMP4Header(box)
	if err != nil {
		return err
	}
	if hdr.size != int64(len(box)) {
		return fmt.Errorf("MP4 box %q size mismatch", hdr.typ)
	}
	payload := box[hdr.hdrLen:]
	switch {
	case hdr.typ == "stco" || hdr.typ == "co64":
		return patchMP4ChunkTable(hdr.typ, payload, mdats)
	case hdr.typ == "meta":
		_, children, err := parseMetaChildren(payload)
		if err != nil {
			return err
		}
		for _, ch := range children {
			if err := patchMP4Box(ch.raw, mdats); err != nil {
				return err
			}
		}
		return nil
	case mp4ContainerTypes[hdr.typ]:
		children, err := parseMP4BoxList(payload)
		if err != nil {
			return fmt.Errorf("MP4 %s: %w", hdr.typ, err)
		}
		for _, ch := range children {
			if err := patchMP4Box(ch.raw, mdats); err != nil {
				return err
			}
		}
		return nil
	default:
		return nil
	}
}

func patchMP4ChunkTable(typ string, payload []byte, mdats []mdatShift) error {
	if len(payload) < 8 {
		return fmt.Errorf("truncated MP4 %s box", typ)
	}
	if payload[0] != 0 {
		return fmt.Errorf("unsupported MP4 %s version %d", typ, payload[0])
	}
	count := binary.BigEndian.Uint32(payload[4:8])
	width := 4
	if typ == "co64" {
		width = 8
	}
	want := 8 + uint64(count)*uint64(width)
	if uint64(len(payload)) != want {
		return fmt.Errorf("invalid MP4 %s payload size %d (want %d)", typ, len(payload), want)
	}
	for i := uint64(0); i < uint64(count); i++ {
		pos := 8 + int(i)*width
		var old uint64
		if width == 4 {
			old = uint64(binary.BigEndian.Uint32(payload[pos : pos+4]))
		} else {
			old = binary.BigEndian.Uint64(payload[pos : pos+8])
		}
		found := false
		var delta int64
		for _, m := range mdats {
			if m.oldStart < 0 || m.oldEnd < m.oldStart {
				continue
			}
			if old >= uint64(m.oldStart) && old < uint64(m.oldEnd) {
				found = true
				delta = m.delta
				break
			}
		}
		if !found {
			return fmt.Errorf("MP4 %s chunk offset %d is outside any mdat payload", typ, old)
		}
		next := int64(old) + delta
		if next < 0 {
			return fmt.Errorf("MP4 %s chunk offset %d would be negative", typ, old)
		}
		if width == 4 {
			if next > math.MaxUint32 {
				return fmt.Errorf("MP4 stco chunk offset %d overflows 32 bits", next)
			}
			binary.BigEndian.PutUint32(payload[pos:pos+4], uint32(next))
		} else {
			binary.BigEndian.PutUint64(payload[pos:pos+8], uint64(next))
		}
	}
	return nil
}

func (p *mp4Plan) writeSource(w io.Writer) error {
	src, err := os.Open(p.path)
	if err != nil {
		return err
	}
	defer src.Close()
	for _, tp := range p.top {
		if tp.remove {
			continue
		}
		if tp.replacement != nil {
			if _, err := w.Write(tp.replacement); err != nil {
				return err
			}
			continue
		}
		if _, err := io.Copy(w, io.NewSectionReader(src, tp.box.start, tp.box.hdr.size)); err != nil {
			return err
		}
	}
	return nil
}
