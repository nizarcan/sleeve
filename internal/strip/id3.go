package strip

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
)

// ID3v2 tag/frame parsing for MP3 metadata compaction and leading ID3v2
// prefixes on FLAC files. It preserves every non-art frame byte-for-byte and
// leaves unsupported layouts untouched.

type id3ArtRef struct {
	offset int64 // absolute file offset of the image payload
	length int64
}

type id3PrefixPlan struct {
	afterOffset int64
	newTags     []byte
	tagsFound   int
	artFrames   int
	imageBytes  int64
	artRefs     []id3ArtRef
	padding     int64
}

type id3Plan struct {
	path        string
	fileSize    int64
	afterOffset int64
	newTags     []byte
	newSize     int64
	reclaimed   int64
	removedArt  int
	padding     int64
}

func decodeSynchsafe(b []byte) (int, bool) {
	for _, x := range b {
		if x&0x80 != 0 {
			return 0, false
		}
	}
	return int(b[0])<<21 | int(b[1])<<14 | int(b[2])<<7 | int(b[3]), true
}

func encodeSynchsafe(n int) (out [4]byte, ok bool) {
	if n < 0 || n > 0x0FFFFFFF {
		return out, false
	}
	out[0] = byte((n >> 21) & 0x7F)
	out[1] = byte((n >> 14) & 0x7F)
	out[2] = byte((n >> 7) & 0x7F)
	out[3] = byte(n & 0x7F)
	return out, true
}

// planID3Prefix reads zero or more consecutive ID3v2 tags from the start of f.
// When removeArt is true it drops APIC/PIC frames; in both modes it drops ID3
// padding and preserves all other frames byte-for-byte.
func planID3Prefix(f *os.File, fileSize int64, removeArt bool) (*id3PrefixPlan, error) {
	offset := int64(0)
	var newTags bytes.Buffer
	plan := &id3PrefixPlan{}
	for {
		if offset+10 > fileSize {
			break
		}
		var hdr [10]byte
		if _, err := f.ReadAt(hdr[:], offset); err != nil {
			return nil, err
		}
		if hdr[0] != 'I' || hdr[1] != 'D' || hdr[2] != '3' {
			break
		}
		major, rev, flags := hdr[3], hdr[4], hdr[5]
		var footer bool
		switch major {
		case 2:
			if flags&^byte(0xC0) != 0 {
				return nil, fmt.Errorf("corrupt ID3v2.2 flags 0x%02x", flags)
			}
			if flags&0x80 != 0 {
				return nil, fmt.Errorf("unsupported ID3v2.2 unsynchronisation")
			}
			if flags&0x40 != 0 {
				return nil, fmt.Errorf("unsupported ID3v2.2 compression")
			}
		case 3:
			if flags&^byte(0xE0) != 0 {
				return nil, fmt.Errorf("corrupt ID3v2.3 flags 0x%02x", flags)
			}
			if flags&0x80 != 0 {
				return nil, fmt.Errorf("unsupported ID3v2.3 unsynchronisation")
			}
			if flags&0x40 != 0 {
				return nil, fmt.Errorf("unsupported ID3v2.3 extended header")
			}
		case 4:
			if flags&^byte(0xF0) != 0 {
				return nil, fmt.Errorf("corrupt ID3v2.4 flags 0x%02x", flags)
			}
			if flags&0x80 != 0 {
				return nil, fmt.Errorf("unsupported ID3v2.4 unsynchronisation")
			}
			if flags&0x40 != 0 {
				return nil, fmt.Errorf("unsupported ID3v2.4 extended header")
			}
			footer = flags&0x10 != 0
		default:
			return nil, fmt.Errorf("unsupported ID3v2 version 2.%d", major)
		}
		if rev == 0xFF {
			return nil, fmt.Errorf("invalid ID3v2 revision 0xFF")
		}
		size, ok := decodeSynchsafe(hdr[6:10])
		if !ok {
			return nil, fmt.Errorf("invalid ID3v2 tag size")
		}
		bodyEnd := offset + 10 + int64(size)
		if bodyEnd < offset || bodyEnd > fileSize {
			return nil, fmt.Errorf("ID3v2 tag exceeds file size")
		}
		footerLen := int64(0)
		if footer {
			footerLen = 10
		}
		tagEnd := bodyEnd + footerLen
		if tagEnd < bodyEnd || tagEnd > fileSize {
			return nil, fmt.Errorf("ID3v2 footer exceeds file size")
		}
		body := make([]byte, size)
		if size > 0 {
			if _, err := f.ReadAt(body, offset+10); err != nil {
				return nil, fmt.Errorf("read ID3v2 body: %w", err)
			}
		}
		if footer {
			var fb [10]byte
			if _, err := f.ReadAt(fb[:], bodyEnd); err != nil {
				return nil, fmt.Errorf("read ID3v2 footer: %w", err)
			}
			fsize, ok := decodeSynchsafe(fb[6:10])
			if string(fb[0:3]) != "3DI" || !ok || fb[3] != major || fb[4] != rev || fb[5] != flags || fsize != size {
				return nil, fmt.Errorf("invalid ID3v2.4 footer")
			}
		}

		kept, _, artCount, pad, imageBytes, artRefs, err := parseID3Body(major, body, offset+10, removeArt)
		if err != nil {
			return nil, err
		}
		plan.artFrames += artCount
		plan.padding += int64(pad)
		plan.imageBytes += imageBytes
		plan.artRefs = append(plan.artRefs, artRefs...)

		newSize, ok := encodeSynchsafe(len(kept))
		if !ok {
			return nil, fmt.Errorf("ID3v2 tag too large")
		}
		newFlags := byte(0)
		if major >= 3 {
			newFlags = flags & 0x20 // preserve experimental
		}
		if footer {
			newFlags |= 0x10
		}
		var nh [10]byte
		copy(nh[0:3], "ID3")
		nh[3], nh[4], nh[5] = major, rev, newFlags
		copy(nh[6:10], newSize[:])
		newTags.Write(nh[:])
		newTags.Write(kept)
		if footer {
			var nf [10]byte
			copy(nf[0:3], "3DI")
			nf[3], nf[4], nf[5] = major, rev, newFlags
			copy(nf[6:10], newSize[:])
			newTags.Write(nf[:])
		}
		offset = tagEnd
		plan.tagsFound++
	}
	plan.afterOffset = offset
	plan.newTags = newTags.Bytes()
	return plan, nil
}

func planID3(path string, removeArt bool) (*id3Plan, error) {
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
	prefix, err := planID3Prefix(f, fileSize, removeArt)
	if err != nil {
		return nil, err
	}
	if removeArt && prefix.tagsFound == 0 {
		return nil, fmt.Errorf("no ID3v2 tag found")
	}
	if removeArt && prefix.artFrames == 0 {
		return nil, fmt.Errorf("no ID3v2 APIC/PIC artwork frame found")
	}
	newSize := int64(len(prefix.newTags)) + (fileSize - prefix.afterOffset)
	return &id3Plan{
		path:        path,
		fileSize:    fileSize,
		afterOffset: prefix.afterOffset,
		newTags:     prefix.newTags,
		newSize:     newSize,
		reclaimed:   fileSize - newSize,
		removedArt:  prefix.artFrames,
		padding:     prefix.padding,
	}, nil
}

func parseID3Body(major byte, body []byte, bodyFileOffset int64, removeArt bool) (kept []byte, keptCount, artCount int, padding int, imageBytes int64, artRefs []id3ArtRef, err error) {
	pos := 0
	for pos < len(body) {
		if body[pos] == 0 {
			for _, b := range body[pos:] {
				if b != 0 {
					return nil, 0, 0, 0, 0, nil, fmt.Errorf("non-zero byte in ID3v2 padding")
				}
			}
			padding = len(body) - pos
			break
		}
		var id string
		var hdrLen, size int
		switch major {
		case 2:
			hdrLen = 6
			if len(body)-pos < hdrLen {
				return nil, 0, 0, 0, 0, nil, fmt.Errorf("truncated ID3v2.2 frame header")
			}
			id = string(body[pos : pos+3])
			if !validFrameID(id, 3) {
				return nil, 0, 0, 0, 0, nil, fmt.Errorf("invalid ID3v2.2 frame ID %q", id)
			}
			size = int(body[pos+3])<<16 | int(body[pos+4])<<8 | int(body[pos+5])
		case 3, 4:
			hdrLen = 10
			if len(body)-pos < hdrLen {
				return nil, 0, 0, 0, 0, nil, fmt.Errorf("truncated ID3v2 frame header")
			}
			id = string(body[pos : pos+4])
			if !validFrameID(id, 4) {
				return nil, 0, 0, 0, 0, nil, fmt.Errorf("invalid ID3v2 frame ID %q", id)
			}
			if major == 3 {
				u := binary.BigEndian.Uint32(body[pos+4 : pos+8])
				if uint64(u) > uint64(len(body)) {
					return nil, 0, 0, 0, 0, nil, fmt.Errorf("ID3v2.3 frame %s too large", id)
				}
				size = int(u)
			} else {
				s, ok := decodeSynchsafe(body[pos+4 : pos+8])
				if !ok {
					return nil, 0, 0, 0, 0, nil, fmt.Errorf("invalid ID3v2.4 frame size for %s", id)
				}
				size = s
			}
		default:
			return nil, 0, 0, 0, 0, nil, fmt.Errorf("unsupported ID3v2 version 2.%d", major)
		}
		frameEnd := pos + hdrLen + size
		if frameEnd < pos || frameEnd > len(body) {
			return nil, 0, 0, 0, 0, nil, fmt.Errorf("ID3v2 frame %s exceeds tag body", id)
		}
		isArt := (major == 2 && id == "PIC") || (major >= 3 && id == "APIC")
		if isArt {
			payload := body[pos+hdrLen : frameEnd]
			dataOffset, err := id3ArtPayloadOffset(major, payload)
			if err != nil {
				return nil, 0, 0, 0, 0, nil, fmt.Errorf("malformed ID3v2 %s frame: %w", id, err)
			}
			dataLen := int64(len(payload) - dataOffset)
			artCount++
			imageBytes += dataLen
			artRefs = append(artRefs, id3ArtRef{
				offset: bodyFileOffset + int64(pos+hdrLen+dataOffset),
				length: dataLen,
			})
			if removeArt {
				pos = frameEnd
				continue
			}
		}
		kept = append(kept, body[pos:frameEnd]...)
		keptCount++
		pos = frameEnd
	}
	return kept, keptCount, artCount, padding, imageBytes, artRefs, nil
}

// id3ArtPayloadOffset returns the offset of image bytes within an APIC/PIC
// frame payload after the encoding, MIME/format, picture type, and description.
func id3ArtPayloadOffset(major byte, payload []byte) (int, error) {
	if len(payload) < 1 {
		return 0, fmt.Errorf("empty payload")
	}
	enc := payload[0]
	pos := 1
	if major == 2 {
		// encoding (1) + image format (3) + picture type (1)
		if len(payload) < 5 {
			return 0, fmt.Errorf("payload too short")
		}
		pos = 5
	} else {
		mimeEnd := bytes.IndexByte(payload[pos:], 0)
		if mimeEnd < 0 {
			return 0, fmt.Errorf("unterminated MIME type")
		}
		pos += mimeEnd + 1
		if pos >= len(payload) {
			return 0, fmt.Errorf("missing picture type")
		}
		pos++ // picture type
	}
	switch enc {
	case 0, 3:
		descEnd := bytes.IndexByte(payload[pos:], 0)
		if descEnd < 0 {
			return 0, fmt.Errorf("unterminated description")
		}
		pos += descEnd + 1
	case 1, 2:
		found := false
		for i := pos; i+1 < len(payload); i += 2 {
			if payload[i] == 0 && payload[i+1] == 0 {
				pos = i + 2
				found = true
				break
			}
		}
		if !found {
			return 0, fmt.Errorf("unterminated UTF-16 description")
		}
	default:
		return 0, fmt.Errorf("unsupported text encoding %d", enc)
	}
	if pos > len(payload) {
		return 0, fmt.Errorf("payload too short")
	}
	return pos, nil
}

func validFrameID(id string, n int) bool {
	if len(id) != n {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'A' && c <= 'Z') && !(c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

func (p *id3Plan) writeSource(w io.Writer) error {
	if _, err := w.Write(p.newTags); err != nil {
		return err
	}
	if p.fileSize <= p.afterOffset {
		return nil
	}
	src, err := os.Open(p.path)
	if err != nil {
		return err
	}
	defer src.Close()
	_, err = io.Copy(w, io.NewSectionReader(src, p.afterOffset, p.fileSize-p.afterOffset))
	return err
}
