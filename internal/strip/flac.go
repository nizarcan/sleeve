package strip

import (
	"fmt"
	"io"
	"os"
)

type flacBlock struct {
	offset int64 // absolute file offset of the block header
	typ    byte
	length uint32
}

type flacPlan struct {
	path        string
	fileSize    int64
	flacStart   int64
	prefix      *id3PrefixPlan
	audioOffset int64
	kept        []flacBlock
	newSize     int64
	reclaimed   int64
	pictures    int
	padding     int
}

func planFLAC(path string, removeArt bool) (*flacPlan, error) {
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

	// Some FLAC files are nonstandard and carry one or more leading ID3v2 tags
	// before the fLaC stream. Parse and compact those prefixes together with
	// the FLAC metadata blocks in one rewrite.
	prefix, err := planID3Prefix(f, fileSize, removeArt)
	if err != nil {
		return nil, err
	}
	flacStart := prefix.afterOffset
	if flacStart+4 > fileSize {
		return nil, fmt.Errorf("not a FLAC file")
	}
	var magic [4]byte
	if _, err := f.ReadAt(magic[:], flacStart); err != nil {
		return nil, fmt.Errorf("read FLAC header: %w", err)
	}
	if string(magic[:]) != "fLaC" {
		return nil, fmt.Errorf("not a FLAC file")
	}

	offset := flacStart + 4
	var blocks []flacBlock
	for {
		if offset+4 > fileSize {
			return nil, fmt.Errorf("FLAC metadata truncated at offset %d", offset)
		}
		var hdr [4]byte
		if _, err := f.ReadAt(hdr[:], offset); err != nil {
			return nil, fmt.Errorf("read FLAC block header: %w", err)
		}
		last := hdr[0]&0x80 != 0
		typ := hdr[0] & 0x7F
		length := uint32(hdr[1])<<16 | uint32(hdr[2])<<8 | uint32(hdr[3])
		if typ == 127 {
			return nil, fmt.Errorf("invalid FLAC metadata block type 127")
		}
		if offset+4+int64(length) > fileSize {
			return nil, fmt.Errorf("FLAC metadata block at offset %d exceeds file size", offset)
		}
		if len(blocks) == 0 && (typ != 0 || length != 34) {
			return nil, fmt.Errorf("FLAC file does not start with STREAMINFO")
		}
		blocks = append(blocks, flacBlock{offset: offset, typ: typ, length: length})
		offset += 4 + int64(length)
		if last {
			break
		}
		if offset >= fileSize {
			return nil, fmt.Errorf("FLAC metadata missing last-block flag")
		}
	}
	if len(blocks) == 0 {
		return nil, fmt.Errorf("FLAC file has no metadata blocks")
	}

	p := &flacPlan{
		path:        path,
		fileSize:    fileSize,
		flacStart:   flacStart,
		prefix:      prefix,
		audioOffset: offset,
		pictures:    countFLACBlocks(blocks, 6),
		padding:     countFLACBlocks(blocks, 1),
	}
	var removed int64
	for _, b := range blocks {
		switch b.typ {
		case 1: // PADDING
			removed += 4 + int64(b.length)
			continue
		case 6: // PICTURE
			if removeArt {
				removed += 4 + int64(b.length)
				continue
			}
		}
		p.kept = append(p.kept, b)
	}
	if !removeArt && prefix.artFrames > 0 {
		return nil, fmt.Errorf("FLAC ID3v2 prefix still has %d artwork frame(s); refusing padding-only rewrite", prefix.artFrames)
	}
	if removeArt && p.pictures == 0 && prefix.artFrames == 0 {
		return nil, fmt.Errorf("no embedded artwork found in FLAC metadata or ID3v2 prefix")
	}
	if len(p.kept) == 0 {
		return nil, fmt.Errorf("FLAC compaction would remove every metadata block")
	}
	prefixReclaim := prefix.afterOffset - int64(len(prefix.newTags))
	p.reclaimed = removed + prefixReclaim
	p.newSize = fileSize - p.reclaimed
	return p, nil
}

func countFLACBlocks(blocks []flacBlock, typ byte) int {
	n := 0
	for _, b := range blocks {
		if b.typ == typ {
			n++
		}
	}
	return n
}

func (p *flacPlan) writeSource(w io.Writer) error {
	src, err := os.Open(p.path)
	if err != nil {
		return err
	}
	defer src.Close()
	if len(p.prefix.newTags) > 0 {
		if _, err := w.Write(p.prefix.newTags); err != nil {
			return err
		}
	}
	if _, err := io.WriteString(w, "fLaC"); err != nil {
		return err
	}
	for i, b := range p.kept {
		var hdr [4]byte
		hdr[0] = b.typ
		if i == len(p.kept)-1 {
			hdr[0] |= 0x80
		}
		hdr[1] = byte(b.length >> 16)
		hdr[2] = byte(b.length >> 8)
		hdr[3] = byte(b.length)
		if _, err := w.Write(hdr[:]); err != nil {
			return err
		}
		if _, err := io.Copy(w, io.NewSectionReader(src, b.offset+4, int64(b.length))); err != nil {
			return err
		}
	}
	if _, err := io.Copy(w, io.NewSectionReader(src, p.audioOffset, p.fileSize-p.audioOffset)); err != nil {
		return err
	}
	return nil
}
