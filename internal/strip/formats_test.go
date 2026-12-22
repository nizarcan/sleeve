package strip

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"go.senan.xyz/taglib"

	"github.com/nizarcan/sleeve/internal/config"
	"github.com/nizarcan/sleeve/internal/library"
	"github.com/nizarcan/sleeve/internal/scan"
	"github.com/nizarcan/sleeve/internal/testlib"
)

// ---- FLAC helpers ----

type testFlacBlock struct {
	typ    byte
	length uint32
	data   []byte
	last   bool
}

func parseTestFLAC(t *testing.T, data []byte) ([]testFlacBlock, []byte) {
	t.Helper()
	if len(data) < 4 || string(data[:4]) != "fLaC" {
		t.Fatalf("missing fLaC marker")
	}
	off := 4
	var blocks []testFlacBlock
	for {
		if off+4 > len(data) {
			t.Fatalf("truncated FLAC metadata at %d", off)
		}
		last := data[off]&0x80 != 0
		typ := data[off] & 0x7F
		length := uint32(data[off+1])<<16 | uint32(data[off+2])<<8 | uint32(data[off+3])
		if off+4+int(length) > len(data) {
			t.Fatalf("truncated FLAC block at %d", off)
		}
		blocks = append(blocks, testFlacBlock{
			typ: typ, length: length, last: last,
			data: append([]byte(nil), data[off+4:off+4+int(length)]...),
		})
		off += 4 + int(length)
		if last {
			break
		}
	}
	return blocks, append([]byte(nil), data[off:]...)
}

func addTestFLACPadding(t *testing.T, path string, pad int) {
	t.Helper()
	data := readFile(t, path)
	blocks, audio := parseTestFLAC(t, data)
	var out bytes.Buffer
	out.WriteString("fLaC")
	for _, b := range blocks {
		var hdr [4]byte
		hdr[0] = b.typ // clear last flag; padding will be last
		hdr[1] = byte(b.length >> 16)
		hdr[2] = byte(b.length >> 8)
		hdr[3] = byte(b.length)
		out.Write(hdr[:])
		out.Write(b.data)
	}
	var hdr [4]byte
	hdr[0] = 0x80 | 1
	hdr[1] = byte(pad >> 16)
	hdr[2] = byte(pad >> 8)
	hdr[3] = byte(pad)
	out.Write(hdr[:])
	out.Write(make([]byte, pad))
	out.Write(audio)
	if err := os.WriteFile(path, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFLACStripCompactsArtAndPadding(t *testing.T) {
	root := t.TempDir()
	path := testlib.Track(t, root, "Artist/Album/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Example Album", "TITLE": "Track"})
	if err := taglib.WriteImage(path, makeJPEG(t, 600, 600, 120)); err != nil {
		t.Fatal(err)
	}
	addTestFLACPadding(t, path, 4096)

	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	beforeData := readFile(t, path)
	beforeBlocks, beforeAudio := parseTestFLAC(t, beforeData)
	var kept []testFlacBlock
	var removedBytes int64
	for _, b := range beforeBlocks {
		if b.typ == 1 || b.typ == 6 {
			removedBytes += 4 + int64(len(b.data))
			continue
		}
		kept = append(kept, b)
	}
	if removedBytes == 0 {
		t.Fatal("fixture had no picture/padding to remove")
	}
	beforeTags := readTags(t, path)
	imageBytes := int64(len(makeJPEG(t, 600, 600, 120))) // count sanity only; actual read below
	img, err := taglib.ReadImage(path)
	if err != nil {
		t.Fatal(err)
	}
	imageBytes = int64(len(img))

	dry, err := rewriteTrack(path, true, true)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !dry.changed || dry.images != 1 || dry.imageBytes != imageBytes || dry.reclaimed != removedBytes {
		t.Fatalf("dry run = %+v; want images=1 image_bytes=%d reclaimed=%d", dry, imageBytes, removedBytes)
	}
	if !bytes.Equal(beforeData, readFile(t, path)) {
		t.Fatal("dry run modified FLAC")
	}

	applied, err := rewriteTrack(path, false, true)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !applied.changed || applied.images != 1 || applied.imageBytes != imageBytes || applied.reclaimed != removedBytes {
		t.Fatalf("apply = %+v; want reclaimed=%d", applied, removedBytes)
	}
	afterData := readFile(t, path)
	if len(afterData) != len(beforeData)-int(removedBytes) {
		t.Fatalf("file size = %d, want %d (delta %d)", len(afterData), len(beforeData)-int(removedBytes), len(beforeData)-len(afterData))
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode after rewrite = %v, err=%v; want 0600", info.Mode().Perm(), err)
	}
	afterBlocks, afterAudio := parseTestFLAC(t, afterData)
	if !bytes.Equal(beforeAudio, afterAudio) {
		t.Fatal("FLAC audio frames changed")
	}
	for i, b := range afterBlocks {
		if b.typ == 1 || b.typ == 6 {
			t.Fatalf("block type %d remained after strip", b.typ)
		}
		if b.last != (i == len(afterBlocks)-1) {
			t.Errorf("block %d last flag = %v, want %v", i, b.last, i == len(afterBlocks)-1)
		}
	}
	if len(afterBlocks) != len(kept) {
		t.Fatalf("kept blocks = %d, want %d", len(afterBlocks), len(kept))
	}
	for i := range kept {
		if afterBlocks[i].typ != kept[i].typ || afterBlocks[i].length != kept[i].length || !bytes.Equal(afterBlocks[i].data, kept[i].data) {
			t.Fatalf("block %d changed during FLAC rewrite", i)
		}
	}
	if props, err := taglib.ReadProperties(path); err != nil || len(props.Images) != 0 {
		t.Fatalf("images after strip: %v, props=%+v", err, props)
	}
	if !reflect.DeepEqual(beforeTags, readTags(t, path)) {
		t.Fatalf("tags changed: %v -> %v", beforeTags, readTags(t, path))
	}
	if again, err := rewriteTrack(path, false, true); err != nil || again.changed {
		t.Fatalf("idempotent strip = %+v, %v", again, err)
	}
}

func TestFLACCompactPaddingOnly(t *testing.T) {
	root := t.TempDir()
	path := testlib.Track(t, root, "Artist/Album/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Example Album", "TITLE": "Track"})
	addTestFLACPadding(t, path, 2048)
	before := readFile(t, path)
	beforeBlocks, beforeAudio := parseTestFLAC(t, before)
	var wantPadding int64
	for _, b := range beforeBlocks {
		if b.typ == 1 {
			wantPadding += 4 + int64(len(b.data))
		}
	}
	if wantPadding < 2048 {
		t.Fatalf("fixture padding = %d", wantPadding)
	}
	tags := readTags(t, path)

	dry, err := rewriteTrack(path, true, false)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !dry.changed || dry.reclaimed != wantPadding || dry.images != 0 {
		t.Fatalf("dry run = %+v, want reclaimed %d", dry, wantPadding)
	}
	if !bytes.Equal(before, readFile(t, path)) {
		t.Fatal("dry run modified FLAC")
	}
	applied, err := rewriteTrack(path, false, false)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if applied.reclaimed != dry.reclaimed {
		t.Fatalf("apply reclaimed %d, dry run predicted %d", applied.reclaimed, dry.reclaimed)
	}
	after := readFile(t, path)
	if int64(len(before)-len(after)) != wantPadding {
		t.Fatalf("shrink = %d, want %d", len(before)-len(after), wantPadding)
	}
	blocks, audio := parseTestFLAC(t, after)
	for i, b := range blocks {
		if b.typ == 1 {
			t.Fatal("PADDING block remained")
		}
		if b.last != (i == len(blocks)-1) {
			t.Errorf("block %d last flag = %v", i, b.last)
		}
	}
	if !bytes.Equal(beforeAudio, audio) {
		t.Fatal("audio frames changed")
	}
	if !reflect.DeepEqual(tags, readTags(t, path)) {
		t.Fatal("tags changed")
	}
	if again, err := rewriteTrack(path, false, false); err != nil || again.changed || again.reclaimed != 0 {
		t.Fatalf("idempotent compact = %+v, %v", again, err)
	}
}

// ---- MP3/ID3 helpers ----

func mp3AudioOnly(t *testing.T) []byte {
	t.Helper()
	path := testlib.Track(t, t.TempDir(), "a.mp3", map[string]string{"TITLE": "x"})
	data := readFile(t, path)
	if len(data) >= 10 && string(data[:3]) == "ID3" {
		size, ok := decodeSynchsafe(data[6:10])
		if !ok {
			t.Fatal("bad fixture ID3 size")
		}
		end := 10 + size
		if data[3] == 4 && data[5]&0x10 != 0 {
			end += 10
		}
		return data[end:]
	}
	return data
}

func id3TextPayload(s string) []byte { return append([]byte{0}, []byte(s)...) }

func id3APICPayload(img []byte) []byte {
	var b bytes.Buffer
	b.WriteByte(0)
	b.WriteString("image/jpeg")
	b.WriteByte(0)
	b.WriteByte(3)
	b.WriteByte(0)
	b.Write(img)
	return b.Bytes()
}

func id3PICPayload(img []byte) []byte {
	var b bytes.Buffer
	b.WriteByte(0)
	b.WriteString("JPG")
	b.WriteByte(3)
	b.WriteByte(0)
	b.Write(img)
	return b.Bytes()
}

func id3Frame(major byte, id string, payload []byte) []byte {
	var b bytes.Buffer
	switch major {
	case 2:
		b.WriteString(id)
		b.WriteByte(byte(len(payload) >> 16))
		b.WriteByte(byte(len(payload) >> 8))
		b.WriteByte(byte(len(payload)))
	default:
		b.WriteString(id)
		if major == 3 {
			var sz [4]byte
			binary.BigEndian.PutUint32(sz[:], uint32(len(payload)))
			b.Write(sz[:])
		} else {
			sz, ok := encodeSynchsafe(len(payload))
			if !ok {
				panic("frame too large")
			}
			b.Write(sz[:])
		}
		b.Write([]byte{0, 0})
	}
	b.Write(payload)
	return b.Bytes()
}

func buildID3Tag(t *testing.T, major, rev, flags byte, body []byte, footer bool) []byte {
	t.Helper()
	if footer {
		if major != 4 {
			t.Fatal("footer only v2.4")
		}
		flags |= 0x10
	}
	sz, ok := encodeSynchsafe(len(body))
	if !ok {
		t.Fatal("tag too large")
	}
	var out bytes.Buffer
	out.WriteString("ID3")
	out.WriteByte(major)
	out.WriteByte(rev)
	out.WriteByte(flags)
	out.Write(sz[:])
	out.Write(body)
	if footer {
		out.WriteString("3DI")
		out.WriteByte(major)
		out.WriteByte(rev)
		out.WriteByte(flags)
		out.Write(sz[:])
	}
	return out.Bytes()
}

func splitID3ForTest(t *testing.T, data []byte) (tag []byte, audio []byte, major byte, footer bool) {
	t.Helper()
	if len(data) < 10 || string(data[:3]) != "ID3" {
		t.Fatal("no ID3v2 tag")
	}
	major = data[3]
	footer = major == 4 && data[5]&0x10 != 0
	size, ok := decodeSynchsafe(data[6:10])
	if !ok {
		t.Fatal("bad synchsafe size")
	}
	end := 10 + size
	if footer {
		end += 10
	}
	if end > len(data) {
		t.Fatal("tag exceeds data")
	}
	return data[:end], data[end:], major, footer
}

func TestID3StripVersions(t *testing.T) {
	audio := mp3AudioOnly(t)
	jpeg := makeJPEG(t, 500, 500, 128)
	textPayload := id3TextPayload("Example Title")

	for _, tc := range []struct {
		name   string
		major  byte
		footer bool
	}{
		{"v2.2", 2, false},
		{"v2.3", 3, false},
		{"v2.4", 4, false},
		{"v2.4-footer", 4, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var textID, artID string
			var artPayload []byte
			switch tc.major {
			case 2:
				textID, artID, artPayload = "TT2", "PIC", id3PICPayload(jpeg)
			case 3, 4:
				textID, artID, artPayload = "TIT2", "APIC", id3APICPayload(jpeg)
			}
			textFrame := id3Frame(tc.major, textID, textPayload)
			artFrame := id3Frame(tc.major, artID, artPayload)
			padding := make([]byte, 300)
			body := append(append(append([]byte(nil), textFrame...), artFrame...), padding...)
			tag := buildID3Tag(t, tc.major, 0, 0, body, tc.footer)
			beforeFile := append(append([]byte(nil), tag...), audio...)

			path := filepath.Join(t.TempDir(), "track.mp3")
			if err := os.WriteFile(path, beforeFile, 0o644); err != nil {
				t.Fatal(err)
			}
			props, err := taglib.ReadProperties(path)
			if err != nil {
				t.Fatalf("fixture properties: %v", err)
			}
			if len(props.Images) != 1 {
				t.Fatalf("fixture images = %d, want 1", len(props.Images))
			}
			tags := readTags(t, path)

			dry, err := rewriteTrack(path, true, true)
			if err != nil {
				t.Fatalf("dry run: %v", err)
			}
			wantReclaimed := int64(len(artFrame) + len(padding))
			if !dry.changed || dry.images != 1 || dry.imageBytes != int64(len(jpeg)) || dry.reclaimed != wantReclaimed {
				t.Fatalf("dry run = %+v; want reclaimed=%d", dry, wantReclaimed)
			}
			if !bytes.Equal(beforeFile, readFile(t, path)) {
				t.Fatal("dry run modified MP3")
			}

			applied, err := rewriteTrack(path, false, true)
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			if applied.reclaimed != dry.reclaimed || applied.images != 1 || applied.imageBytes != int64(len(jpeg)) {
				t.Fatalf("apply = %+v; dry run = %+v", applied, dry)
			}
			after := readFile(t, path)
			if int64(len(beforeFile)-len(after)) != applied.reclaimed {
				t.Fatalf("actual shrink = %d, reported = %d", len(beforeFile)-len(after), applied.reclaimed)
			}
			newTag, newAudio, maj, hasFooter := splitID3ForTest(t, after)
			if maj != tc.major || hasFooter != tc.footer {
				t.Fatalf("tag version/footer = v2.%d/%v, want v2.%d/%v", maj, hasFooter, tc.major, tc.footer)
			}
			if !bytes.Equal(newAudio, audio) {
				t.Fatal("MP3 audio payload changed")
			}
			newBody := newTag[10 : len(newTag)-boolInt(hasFooter)*10]
			if !bytes.Equal(newBody, textFrame) {
				t.Fatalf("kept frames changed: got %d bytes, want original text frame %d bytes", len(newBody), len(textFrame))
			}
			if props, err := taglib.ReadProperties(path); err != nil || len(props.Images) != 0 {
				t.Fatalf("images after strip: %v, props=%+v", err, props)
			}
			if !reflect.DeepEqual(tags, readTags(t, path)) {
				t.Fatalf("tags changed: %v -> %v", tags, readTags(t, path))
			}
			if again, err := rewriteTrack(path, false, true); err != nil || again.changed {
				t.Fatalf("idempotent strip = %+v, %v", again, err)
			}
		})
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestID3CompactPaddingOnly(t *testing.T) {
	audio := mp3AudioOnly(t)
	textFrame := id3Frame(4, "TIT2", id3TextPayload("Example Title"))
	padding := make([]byte, 512)
	body := append(append([]byte(nil), textFrame...), padding...)
	tag := buildID3Tag(t, 4, 0, 0, body, false)
	path := filepath.Join(t.TempDir(), "track.mp3")
	before := append(append([]byte(nil), tag...), audio...)
	if err := os.WriteFile(path, before, 0o644); err != nil {
		t.Fatal(err)
	}
	tags := readTags(t, path)

	dry, err := rewriteTrack(path, true, false)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !dry.changed || dry.reclaimed != int64(len(padding)) {
		t.Fatalf("dry run = %+v, want reclaimed %d", dry, len(padding))
	}
	if !bytes.Equal(before, readFile(t, path)) {
		t.Fatal("dry run modified MP3")
	}
	applied, err := rewriteTrack(path, false, false)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if applied.reclaimed != dry.reclaimed {
		t.Fatalf("apply reclaimed %d, dry run %d", applied.reclaimed, dry.reclaimed)
	}
	after := readFile(t, path)
	if int64(len(before)-len(after)) != applied.reclaimed {
		t.Fatal("actual shrink mismatch")
	}
	newTag, newAudio, _, _ := splitID3ForTest(t, after)
	if !bytes.Equal(newTag[10:], textFrame) {
		t.Fatal("non-padding frames changed")
	}
	if !bytes.Equal(newAudio, audio) {
		t.Fatal("audio payload changed")
	}
	if !reflect.DeepEqual(tags, readTags(t, path)) {
		t.Fatal("tags changed")
	}
	if again, err := rewriteTrack(path, false, false); err != nil || again.changed {
		t.Fatalf("idempotent compact = %+v, %v", again, err)
	}
}

func TestID3RejectsUnsupportedLayouts(t *testing.T) {
	audio := mp3AudioOnly(t)
	textFrame := id3Frame(3, "TIT2", id3TextPayload("Example Title"))
	badCases := map[string][]byte{
		"unsync-v23": buildID3Tag(t, 3, 0, 0x80, append(append([]byte(nil), textFrame...), make([]byte, 32)...), false),
	}
	// Extended header flag on v2.3.
	badCases["ext-header-v23"] = buildID3Tag(t, 3, 0, 0x40, append(append([]byte(nil), textFrame...), make([]byte, 32)...), false)
	// Frame size larger than the tag body.
	truncFrame := append([]byte(nil), textFrame...)
	truncFrame[7] = 0xFF
	truncFrame[8] = 0xFF
	truncFrame[9] = 0xFF
	badCases["truncated-frame"] = buildID3Tag(t, 3, 0, 0, truncFrame, false)
	// Unsupported major version.
	badCases["v2.5"] = buildID3Tag(t, 5, 0, 0, nil, false)

	for name, tag := range badCases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "track.mp3")
			before := append(append([]byte(nil), tag...), audio...)
			if err := os.WriteFile(path, before, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := planID3(path, true); err == nil {
				t.Fatal("expected error for unsupported/corrupt ID3 tag")
			}
			if !bytes.Equal(before, readFile(t, path)) {
				t.Fatal("failed plan modified file")
			}
		})
	}
}

// ---- M4A helpers ----

func makeM4AFixture(t *testing.T, faststart bool, art bool) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	path := filepath.Join(t.TempDir(), "track.m4a")
	args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=0.3",
		"-c:a", "aac", "-b:a", "64k"}
	if faststart {
		args = append(args, "-movflags", "+faststart")
	}
	args = append(args, path)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}
	if err := taglib.WriteTags(path, map[string][]string{
		"TITLE": {"Track"}, "ARTIST": {"Artist"}, "ALBUM": {"Example Album"}, "TRACKNUMBER": {"1"},
	}, taglib.Clear); err != nil {
		t.Fatal(err)
	}
	if art {
		if err := taglib.WriteImage(path, makeJPEG(t, 600, 600, 128)); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func findTopMdatPayloadForTest(t *testing.T, data []byte) []byte {
	t.Helper()
	boxes, err := parseMP4BoxList(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range boxes {
		if b.hdr.typ == "mdat" {
			return b.raw[b.hdr.hdrLen:]
		}
	}
	t.Fatal("no mdat found")
	return nil
}

func hasMP4BoxTypeForTest(t *testing.T, data []byte, target string) bool {
	t.Helper()
	boxes, err := parseMP4BoxList(data)
	if err != nil {
		return false
	}
	var walk func(box []byte) bool
	walk = func(box []byte) bool {
		hdr, err := parseMP4Header(box)
		if err != nil {
			return false
		}
		if hdr.typ == target {
			return true
		}
		payload := box[hdr.hdrLen:]
		switch {
		case hdr.typ == "meta":
			_, children, err := parseMetaChildren(payload)
			if err != nil {
				return false
			}
			for _, ch := range children {
				if walk(ch.raw) {
					return true
				}
			}
		case mp4ContainerTypes[hdr.typ]:
			children, err := parseMP4BoxList(payload)
			if err != nil {
				return false
			}
			for _, ch := range children {
				if walk(ch.raw) {
					return true
				}
			}
		}
		return false
	}
	for _, b := range boxes {
		if walk(b.raw) {
			return true
		}
	}
	return false
}

func stcoOffsetsForTest(t *testing.T, moov []byte) []uint64 {
	t.Helper()
	var out []uint64
	var walk func(box []byte)
	walk = func(box []byte) {
		hdr, err := parseMP4Header(box)
		if err != nil {
			t.Fatal(err)
		}
		payload := box[hdr.hdrLen:]
		switch {
		case hdr.typ == "stco":
			count := binary.BigEndian.Uint32(payload[4:8])
			for i := uint32(0); i < count; i++ {
				off := 8 + int(i)*4
				out = append(out, uint64(binary.BigEndian.Uint32(payload[off:off+4])))
			}
		case hdr.typ == "co64":
			count := binary.BigEndian.Uint32(payload[4:8])
			for i := uint32(0); i < count; i++ {
				off := 8 + int(i)*8
				out = append(out, binary.BigEndian.Uint64(payload[off:off+8]))
			}
		case hdr.typ == "meta":
			_, children, err := parseMetaChildren(payload)
			if err != nil {
				t.Fatal(err)
			}
			for _, ch := range children {
				walk(ch.raw)
			}
		case mp4ContainerTypes[hdr.typ]:
			children, err := parseMP4BoxList(payload)
			if err != nil {
				t.Fatal(err)
			}
			for _, ch := range children {
				walk(ch.raw)
			}
		}
	}
	walk(moov)
	return out
}

func topBoxForTest(t *testing.T, data []byte, typ string) (raw []byte, start int) {
	t.Helper()
	boxes, err := parseMP4BoxList(data)
	if err != nil {
		t.Fatal(err)
	}
	off := 0
	for _, b := range boxes {
		if b.hdr.typ == typ {
			return b.raw, off
		}
		off += len(b.raw)
	}
	t.Fatalf("no %s box", typ)
	return nil, 0
}

func TestMP4StripAndChunkOffsets(t *testing.T) {
	for _, faststart := range []bool{false, true} {
		name := "mdat-before-moov"
		if faststart {
			name = "moov-before-mdat"
		}
		t.Run(name, func(t *testing.T) {
			path := makeM4AFixture(t, faststart, true)
			beforeData := readFile(t, path)
			if !hasMP4BoxTypeForTest(t, beforeData, "covr") {
				t.Fatal("fixture has no covr")
			}
			mdatBefore := findTopMdatPayloadForTest(t, beforeData)
			moovBefore, _ := topBoxForTest(t, beforeData, "moov")
			oldMdatRaw, oldMdatStart := topBoxForTest(t, beforeData, "mdat")
			oldMdatHdr, err := parseMP4Header(oldMdatRaw)
			if err != nil {
				t.Fatal(err)
			}
			oldPayloadStart := uint64(oldMdatStart + oldMdatHdr.hdrLen)
			oldOffsets := stcoOffsetsForTest(t, moovBefore)
			if len(oldOffsets) == 0 {
				t.Fatal("fixture had no stco offsets")
			}
			tags := readTags(t, path)
			props, err := taglib.ReadProperties(path)
			if err != nil || len(props.Images) == 0 {
				t.Fatalf("fixture props/images: %v %+v", err, props)
			}

			dry, err := rewriteTrack(path, true, true)
			if err != nil {
				t.Fatalf("dry run: %v", err)
			}
			if !dry.changed || dry.images == 0 || dry.imageBytes == 0 || dry.reclaimed <= 0 {
				t.Fatalf("dry run = %+v", dry)
			}
			if !bytes.Equal(beforeData, readFile(t, path)) {
				t.Fatal("dry run modified M4A")
			}
			applied, err := rewriteTrack(path, false, true)
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			if applied.reclaimed != dry.reclaimed || applied.images != dry.images || applied.imageBytes != dry.imageBytes {
				t.Fatalf("apply = %+v; dry = %+v", applied, dry)
			}
			afterData := readFile(t, path)
			if len(beforeData)-len(afterData) != int(applied.reclaimed) {
				t.Fatalf("shrink = %d, reported = %d", len(beforeData)-len(afterData), applied.reclaimed)
			}
			if !bytes.Equal(mdatBefore, findTopMdatPayloadForTest(t, afterData)) {
				t.Fatal("mdat payload changed")
			}
			for _, tbox := range []string{"covr", "free", "skip"} {
				if hasMP4BoxTypeForTest(t, afterData, tbox) {
					t.Errorf("%s box still present", tbox)
				}
			}
			moov, _ := topBoxForTest(t, afterData, "moov")
			offsets := stcoOffsetsForTest(t, moov)
			if len(offsets) != len(oldOffsets) {
				t.Fatalf("stco offset count = %d, want %d", len(offsets), len(oldOffsets))
			}
			mdatRaw, mdatStart := topBoxForTest(t, afterData, "mdat")
			mdatHdr, _ := parseMP4Header(mdatRaw)
			mdatPayloadStart := uint64(mdatStart + mdatHdr.hdrLen)
			mdatPayloadEnd := uint64(mdatStart + len(mdatRaw))
			for i, off := range offsets {
				if off < mdatPayloadStart || off >= mdatPayloadEnd {
					t.Errorf("chunk offset %d outside new mdat payload [%d,%d)", off, mdatPayloadStart, mdatPayloadEnd)
				}
				if oldOffsets[i]-oldPayloadStart != off-mdatPayloadStart {
					t.Errorf("chunk %d moved relative to mdat: old rel %d, new rel %d",
						i, oldOffsets[i]-oldPayloadStart, off-mdatPayloadStart)
				}
			}
			if props, err := taglib.ReadProperties(path); err != nil || len(props.Images) != 0 {
				t.Fatalf("images after strip: %v %+v", err, props)
			}
			if !reflect.DeepEqual(tags, readTags(t, path)) {
				t.Fatalf("tags changed: %v -> %v", tags, readTags(t, path))
			}
			if again, err := rewriteTrack(path, false, true); err != nil || again.changed {
				t.Fatalf("idempotent strip = %+v, %v", again, err)
			}
		})
	}
}

func TestMP4CompactPaddingOnlyAfterTaglib(t *testing.T) {
	path := makeM4AFixture(t, false, false)
	if err := taglib.WriteImage(path, makeJPEG(t, 600, 600, 128)); err != nil {
		t.Fatal(err)
	}
	if err := taglib.WriteImage(path, nil); err != nil {
		t.Fatal(err)
	}
	before := readFile(t, path)
	if !hasMP4BoxTypeForTest(t, before, "free") || !hasMP4BoxTypeForTest(t, before, "covr") {
		t.Fatal("taglib did not leave free/covr bloat")
	}
	props, err := taglib.ReadProperties(path)
	if err != nil || len(props.Images) != 0 {
		t.Fatalf("fixture images: %v %+v", err, props)
	}
	tags := readTags(t, path)
	mdat := findTopMdatPayloadForTest(t, before)

	dry, err := rewriteTrack(path, true, false)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !dry.changed || dry.reclaimed <= 0 {
		t.Fatalf("dry run = %+v", dry)
	}
	if !bytes.Equal(before, readFile(t, path)) {
		t.Fatal("dry run modified M4A")
	}
	applied, err := rewriteTrack(path, false, false)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if applied.reclaimed != dry.reclaimed {
		t.Fatalf("apply reclaimed %d, dry run %d", applied.reclaimed, dry.reclaimed)
	}
	after := readFile(t, path)
	if len(before)-len(after) != int(applied.reclaimed) {
		t.Fatalf("shrink = %d, reported = %d", len(before)-len(after), applied.reclaimed)
	}
	for _, tbox := range []string{"covr", "free", "skip"} {
		if hasMP4BoxTypeForTest(t, after, tbox) {
			t.Errorf("%s box remained", tbox)
		}
	}
	if !bytes.Equal(mdat, findTopMdatPayloadForTest(t, after)) {
		t.Fatal("mdat payload changed")
	}
	if !reflect.DeepEqual(tags, readTags(t, path)) {
		t.Fatal("tags changed")
	}
	if again, err := rewriteTrack(path, false, false); err != nil || again.changed {
		t.Fatalf("idempotent compact = %+v, %v", again, err)
	}
}

func TestMP4InvalidChunkOffsetLeavesFileUntouched(t *testing.T) {
	path := makeM4AFixture(t, true, true)
	data := readFile(t, path)
	moov, moovStart := topBoxForTest(t, data, "moov")
	idx := bytes.Index(moov, []byte("stco"))
	if idx < 4 {
		t.Fatal("fixture has no stco box")
	}
	// stco box starts 4 bytes before the type; entry table starts at box+16.
	entryPos := moovStart + idx - 4 + 16
	binary.BigEndian.PutUint32(data[entryPos:entryPos+4], 1)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	before := readFile(t, path)
	if _, err := rewriteTrack(path, false, true); err == nil {
		t.Fatal("expected error for chunk offset outside mdat")
	}
	if !bytes.Equal(before, readFile(t, path)) {
		t.Fatal("invalid MP4 was modified")
	}
}

// ---- FLAC with nonstandard leading ID3v2 prefix ----

func prependID3ToFLAC(t *testing.T, path string, tag []byte) {
	t.Helper()
	data := readFile(t, path)
	out := append(append([]byte(nil), tag...), data...)
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatal(err)
	}
}

func makeFLACID3PrefixTag(t *testing.T, withArt bool, padding int, jpeg []byte) (tag, textFrame, artFrame []byte) {
	t.Helper()
	textFrame = id3Frame(3, "TIT2", id3TextPayload("Example Title"))
	body := append([]byte(nil), textFrame...)
	if withArt {
		artFrame = id3Frame(3, "APIC", id3APICPayload(jpeg))
		body = append(body, artFrame...)
	}
	body = append(body, make([]byte, padding)...)
	tag = buildID3Tag(t, 3, 0, 0, body, false)
	return tag, textFrame, artFrame
}

func TestFLACID3PrefixStrip(t *testing.T) {
	jpeg := makeJPEG(t, 600, 600, 140)
	for _, tc := range []struct {
		name        string
		nativeImage bool
	}{
		{"apic-only", false},
		{"apic-and-flac-picture", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := testlib.Track(t, root, "Artist/Example Album/01.flac",
				map[string]string{"ARTIST": "Artist", "ALBUM": "Example Album", "TITLE": "Track"})
			var nativeImg []byte
			if tc.nativeImage {
				nativeImg = makeJPEG(t, 500, 500, 90)
				if err := taglib.WriteImage(path, nativeImg); err != nil {
					t.Fatal(err)
				}
			}
			addTestFLACPadding(t, path, 1500)
			const id3Padding = 300
			tag, textFrame, artFrame := makeFLACID3PrefixTag(t, true, id3Padding, jpeg)
			prependID3ToFLAC(t, path, tag)

			props, err := taglib.ReadProperties(path)
			if err != nil {
				t.Fatal(err)
			}
			if props.Format != "flac" {
				t.Fatalf("format = %q, want flac", props.Format)
			}
			if !tc.nativeImage && len(props.Images) != 0 {
				t.Fatalf("taglib reported %d prefix images, fixture assumption changed", len(props.Images))
			}
			beforeData := readFile(t, path)
			oldTag, flacData, maj, footer := splitID3ForTest(t, beforeData)
			if maj != 3 || footer || !bytes.Equal(oldTag, tag) {
				t.Fatal("bad ID3 fixture")
			}
			beforeBlocks, beforeAudio := parseTestFLAC(t, flacData)
			var kept []testFlacBlock
			var removedBytes int64
			for _, b := range beforeBlocks {
				if b.typ == 1 || b.typ == 6 {
					removedBytes += 4 + int64(len(b.data))
					continue
				}
				kept = append(kept, b)
			}
			expectedReclaimed := removedBytes + int64(len(artFrame)+id3Padding)
			wantImages := 1 + len(props.Images)
			wantImageBytes := int64(len(jpeg))
			for i := range len(props.Images) {
				b, err := taglib.ReadImageOptions(path, i)
				if err != nil {
					t.Fatal(err)
				}
				wantImageBytes += int64(len(b))
			}
			tags := readTags(t, path)

			dry, err := rewriteTrack(path, true, true)
			if err != nil {
				t.Fatalf("dry run: %v", err)
			}
			if !dry.changed || dry.images != wantImages || dry.imageBytes != wantImageBytes || dry.reclaimed != expectedReclaimed {
				t.Fatalf("dry run = %+v; want images=%d image_bytes=%d reclaimed=%d", dry, wantImages, wantImageBytes, expectedReclaimed)
			}
			if !bytes.Equal(beforeData, readFile(t, path)) {
				t.Fatal("dry run modified ID3-prefixed FLAC")
			}

			applied, err := rewriteTrack(path, false, true)
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			if applied != dry {
				t.Fatalf("apply = %+v, dry = %+v", applied, dry)
			}
			afterData := readFile(t, path)
			if int64(len(beforeData)-len(afterData)) != expectedReclaimed {
				t.Fatalf("shrink = %d, want %d", len(beforeData)-len(afterData), expectedReclaimed)
			}
			newTag, newFLAC, newMajor, newFooter := splitID3ForTest(t, afterData)
			if newMajor != 3 || newFooter {
				t.Fatalf("prefix version/footer changed: v2.%d footer=%v", newMajor, newFooter)
			}
			if !bytes.Equal(newTag[10:], textFrame) {
				t.Fatalf("kept ID3v2 frame changed: got %d bytes, want original text frame %d bytes", len(newTag)-10, len(textFrame))
			}
			afterBlocks, afterAudio := parseTestFLAC(t, newFLAC)
			if !bytes.Equal(beforeAudio, afterAudio) {
				t.Fatal("FLAC audio frames changed")
			}
			for i, b := range afterBlocks {
				if b.typ == 1 || b.typ == 6 {
					t.Fatalf("FLAC block type %d remained", b.typ)
				}
				if b.last != (i == len(afterBlocks)-1) {
					t.Errorf("block %d last flag = %v", i, b.last)
				}
			}
			if len(afterBlocks) != len(kept) {
				t.Fatalf("kept FLAC blocks = %d, want %d", len(afterBlocks), len(kept))
			}
			for i := range kept {
				if afterBlocks[i].typ != kept[i].typ || afterBlocks[i].length != kept[i].length || !bytes.Equal(afterBlocks[i].data, kept[i].data) {
					t.Fatalf("FLAC block %d changed", i)
				}
			}
			if props, err := taglib.ReadProperties(path); err != nil || props.Format != "flac" || len(props.Images) != 0 {
				t.Fatalf("after strip properties: %v %+v", err, props)
			}
			if !reflect.DeepEqual(tags, readTags(t, path)) {
				t.Fatalf("tags changed: %v -> %v", tags, readTags(t, path))
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			prefix, err := planID3Prefix(f, int64(len(afterData)), false)
			f.Close()
			if err != nil {
				t.Fatal(err)
			}
			if prefix.artFrames != 0 || prefix.padding != 0 || prefix.tagsFound != 1 {
				t.Fatalf("prefix after strip = %+v", prefix)
			}
			if again, err := rewriteTrack(path, false, true); err != nil || again.changed {
				t.Fatalf("idempotent strip = %+v, %v", again, err)
			}
			if again, err := rewriteTrack(path, false, false); err != nil || again.changed {
				t.Fatalf("compact padding after strip = %+v, %v", again, err)
			}
		})
	}
}

func TestFLACID3PrefixCompactPadding(t *testing.T) {
	root := t.TempDir()
	path := testlib.Track(t, root, "Artist/Example Album/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Example Album", "TITLE": "Track"})
	addTestFLACPadding(t, path, 2048)
	const id3Padding = 512
	tag, textFrame, _ := makeFLACID3PrefixTag(t, false, id3Padding, nil)
	prependID3ToFLAC(t, path, tag)
	beforeData := readFile(t, path)
	_, flacData, _, _ := splitID3ForTest(t, beforeData)
	beforeBlocks, beforeAudio := parseTestFLAC(t, flacData)
	var flacPaddingBytes int64
	var kept []testFlacBlock
	for _, b := range beforeBlocks {
		if b.typ == 1 {
			flacPaddingBytes += 4 + int64(len(b.data))
			continue
		}
		kept = append(kept, b)
	}
	expectedReclaimed := flacPaddingBytes + id3Padding
	tags := readTags(t, path)
	props, err := taglib.ReadProperties(path)
	if err != nil || len(props.Images) != 0 {
		t.Fatalf("fixture properties: %v %+v", err, props)
	}

	dry, err := rewriteTrack(path, true, false)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !dry.changed || dry.reclaimed != expectedReclaimed || dry.images != 0 || dry.imageBytes != 0 {
		t.Fatalf("dry run = %+v; want reclaimed=%d", dry, expectedReclaimed)
	}
	if !bytes.Equal(beforeData, readFile(t, path)) {
		t.Fatal("dry run modified ID3-prefixed FLAC")
	}
	applied, err := rewriteTrack(path, false, false)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if applied.reclaimed != dry.reclaimed {
		t.Fatalf("apply reclaimed %d, dry run %d", applied.reclaimed, dry.reclaimed)
	}
	afterData := readFile(t, path)
	if int64(len(beforeData)-len(afterData)) != expectedReclaimed {
		t.Fatalf("shrink = %d, want %d", len(beforeData)-len(afterData), expectedReclaimed)
	}
	newTag, newFLAC, _, _ := splitID3ForTest(t, afterData)
	if !bytes.Equal(newTag[10:], textFrame) {
		t.Fatal("non-art ID3v2 frame changed")
	}
	afterBlocks, afterAudio := parseTestFLAC(t, newFLAC)
	if !bytes.Equal(beforeAudio, afterAudio) {
		t.Fatal("FLAC audio frames changed")
	}
	for i, b := range afterBlocks {
		if b.typ == 1 {
			t.Fatal("FLAC PADDING block remained")
		}
		if b.last != (i == len(afterBlocks)-1) {
			t.Errorf("block %d last flag = %v", i, b.last)
		}
	}
	if len(afterBlocks) != len(kept) {
		t.Fatalf("kept FLAC blocks = %d, want %d", len(afterBlocks), len(kept))
	}
	for i := range kept {
		if afterBlocks[i].typ != kept[i].typ || afterBlocks[i].length != kept[i].length || !bytes.Equal(afterBlocks[i].data, kept[i].data) {
			t.Fatalf("FLAC block %d changed", i)
		}
	}
	if !reflect.DeepEqual(tags, readTags(t, path)) {
		t.Fatal("tags changed")
	}
	if again, err := rewriteTrack(path, false, false); err != nil || again.changed {
		t.Fatalf("idempotent compact = %+v, %v", again, err)
	}
}

func TestFLACID3PrefixMalformedUntouched(t *testing.T) {
	badTags := map[string][]byte{}
	// Valid header, invalid frame ID.
	badTags["invalid-frame"] = buildID3Tag(t, 3, 0, 0, []byte("!BAD\x00\x00\x00\x01\x00\x00x"), false)
	// Unsupported ID3v2.3 unsynchronisation flag.
	textFrame := id3Frame(3, "TIT2", id3TextPayload("Example Title"))
	badTags["unsupported-flag"] = buildID3Tag(t, 3, 0, 0x80, textFrame, false)
	// Valid ID3 prefix followed by a non-FLAC stream.
	validTextTag := buildID3Tag(t, 3, 0, 0, textFrame, false)
	badTags["missing-flac-magic"] = validTextTag

	for name, tag := range badTags {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := testlib.Track(t, root, "Artist/Example Album/01.flac",
				map[string]string{"ARTIST": "Artist", "ALBUM": "Example Album", "TITLE": "Track"})
			addTestFLACPadding(t, path, 256)
			if name == "missing-flac-magic" {
				data := append(append([]byte(nil), tag...), []byte("not-flac-data")...)
				if err := os.WriteFile(path, data, 0o644); err != nil {
					t.Fatal(err)
				}
			} else {
				prependID3ToFLAC(t, path, tag)
			}
			before := readFile(t, path)
			if _, err := planFLAC(path, true); err == nil {
				t.Fatal("planFLAC accepted malformed ID3/FLAC layout")
			}
			if _, err := rewriteTrack(path, false, true); err == nil {
				t.Fatal("strip succeeded on malformed ID3/FLAC layout")
			}
			if _, err := rewriteTrack(path, false, false); err == nil {
				t.Fatal("compact succeeded on malformed ID3/FLAC layout")
			}
			if !bytes.Equal(before, readFile(t, path)) {
				t.Fatal("malformed ID3-prefixed FLAC was modified")
			}
		})
	}
}

func TestFLACID3PrefixAlbumFlow(t *testing.T) {
	cfg := config.Default()
	cfg.Directory = t.TempDir()
	cfg.Library = filepath.Join(t.TempDir(), "sleeve.db")
	cfg.Workers = 2
	db, err := library.Open(cfg.Library)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	root := cfg.Directory
	jpeg := makeJPEG(t, 600, 600, 150)
	path := testlib.Track(t, root, "Artist/Example Album/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Example Album", "TITLE": "Track"})
	addTestFLACPadding(t, path, 1024)
	const id3Padding = 200
	tag, textFrame, artFrame := makeFLACID3PrefixTag(t, true, id3Padding, jpeg)
	prependID3ToFLAC(t, path, tag)
	beforeData := readFile(t, path)
	_, flacData, _, _ := splitID3ForTest(t, beforeData)
	beforeBlocks, beforeAudio := parseTestFLAC(t, flacData)
	var removedFLACBytes int64
	for _, b := range beforeBlocks {
		if b.typ == 1 || b.typ == 6 {
			removedFLACBytes += 4 + int64(len(b.data))
		}
	}
	expectedReclaimed := removedFLACBytes + int64(len(artFrame)+id3Padding)
	props, err := taglib.ReadProperties(path)
	if err != nil || props.Format != "flac" || len(props.Images) != 0 {
		t.Fatalf("fixture properties: %v %+v", err, props)
	}
	tags := readTags(t, path)

	ctx := context.Background()
	if _, err := scan.Run(ctx, cfg, db, scan.Options{}); err != nil {
		t.Fatal(err)
	}
	_, albums, err := db.Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	hasSidecar := func(dir string) bool {
		_, err := os.Stat(filepath.Join(dir, "cover.jpg"))
		return err == nil
	}
	r := New(cfg, db, hasSidecar)

	dry := r.Run(ctx, albums, Options{DryRun: true})
	if dry.Albums != 1 || dry.Extracted != 1 || dry.Tracks != 1 || dry.Images != 1 || dry.ImageBytes != int64(len(jpeg)) ||
		dry.Reclaimed != expectedReclaimed || dry.Errors != 0 || dry.Skipped != 0 {
		t.Fatalf("dry run result = %+v; want reclaimed=%d", dry, expectedReclaimed)
	}
	if _, err := os.Stat(filepath.Join(root, "Artist/Example Album/cover.jpg")); !os.IsNotExist(err) {
		t.Fatal("dry run wrote sidecar")
	}
	if !bytes.Equal(beforeData, readFile(t, path)) {
		t.Fatal("dry run modified audio")
	}

	applied := r.Run(ctx, albums, Options{})
	if applied.Albums != 1 || applied.Extracted != 1 || applied.Tracks != 1 || applied.Images != 1 ||
		applied.ImageBytes != int64(len(jpeg)) || applied.Reclaimed != expectedReclaimed || applied.Errors != 0 {
		t.Fatalf("apply result = %+v; want reclaimed=%d", applied, expectedReclaimed)
	}
	afterData := readFile(t, path)
	if int64(len(beforeData)-len(afterData)) != expectedReclaimed {
		t.Fatalf("shrink = %d, want %d", len(beforeData)-len(afterData), expectedReclaimed)
	}
	if info, err := os.Stat(filepath.Join(root, "Artist/Example Album/cover.jpg")); err != nil || info.Size() == 0 {
		t.Fatalf("sidecar after apply: %v", err)
	}
	newTag, newFLAC, _, _ := splitID3ForTest(t, afterData)
	if !bytes.Equal(newTag[10:], textFrame) {
		t.Fatal("non-art ID3v2 frame changed")
	}
	_, afterAudio := parseTestFLAC(t, newFLAC)
	if !bytes.Equal(beforeAudio, afterAudio) {
		t.Fatal("FLAC audio frames changed")
	}
	if !reflect.DeepEqual(tags, readTags(t, path)) {
		t.Fatal("tags changed")
	}
	if props, err := taglib.ReadProperties(path); err != nil || len(props.Images) != 0 {
		t.Fatalf("after strip properties: %v %+v", err, props)
	}
	items, _, err := db.Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		p := filepath.Join(root, filepath.FromSlash(it.Path))
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if it.Images != 0 || it.Mtime != info.ModTime().UnixNano() || it.Size != info.Size() {
			t.Errorf("index after apply = %+v; disk mtime=%d size=%d", it, info.ModTime().UnixNano(), info.Size())
		}
	}

	again := r.Run(ctx, albums, Options{DryRun: true, CompactPadding: true})
	if again.Extracted != 0 || again.Tracks != 0 || again.Compacted != 0 || again.Images != 0 || again.Reclaimed != 0 || again.Errors != 0 {
		t.Fatalf("idempotent compact result = %+v", again)
	}
}

func TestFLACID3PrefixCompactPaddingAlbum(t *testing.T) {
	cfg := config.Default()
	cfg.Directory = t.TempDir()
	cfg.Library = filepath.Join(t.TempDir(), "sleeve.db")
	cfg.Workers = 2
	db, err := library.Open(cfg.Library)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	root := cfg.Directory
	path := testlib.Track(t, root, "Artist/Example Album/01.flac",
		map[string]string{"ARTIST": "Artist", "ALBUM": "Example Album", "TITLE": "Track"})
	addTestFLACPadding(t, path, 1024)
	const id3Padding = 256
	tag, textFrame, _ := makeFLACID3PrefixTag(t, false, id3Padding, nil)
	prependID3ToFLAC(t, path, tag)
	if err := os.WriteFile(filepath.Join(root, "Artist/Example Album/cover.jpg"), makeJPEG(t, 350, 350, 50), 0o644); err != nil {
		t.Fatal(err)
	}
	beforeData := readFile(t, path)
	_, flacData, _, _ := splitID3ForTest(t, beforeData)
	beforeBlocks, beforeAudio := parseTestFLAC(t, flacData)
	var flacPaddingBytes int64
	for _, b := range beforeBlocks {
		if b.typ == 1 {
			flacPaddingBytes += 4 + int64(len(b.data))
		}
	}
	expectedReclaimed := flacPaddingBytes + id3Padding
	tags := readTags(t, path)
	props, err := taglib.ReadProperties(path)
	if err != nil || len(props.Images) != 0 {
		t.Fatalf("fixture properties: %v %+v", err, props)
	}

	ctx := context.Background()
	if _, err := scan.Run(ctx, cfg, db, scan.Options{}); err != nil {
		t.Fatal(err)
	}
	_, albums, err := db.Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	hasSidecar := func(dir string) bool {
		_, err := os.Stat(filepath.Join(dir, "cover.jpg"))
		return err == nil
	}
	r := New(cfg, db, hasSidecar)

	dry := r.Run(ctx, albums, Options{DryRun: true, CompactPadding: true})
	if dry.ExistingSidecar != 1 || dry.Compacted != 1 || dry.Reclaimed != expectedReclaimed || dry.Tracks != 0 || dry.Errors != 0 {
		t.Fatalf("dry run result = %+v; want reclaimed=%d", dry, expectedReclaimed)
	}
	if !bytes.Equal(beforeData, readFile(t, path)) {
		t.Fatal("dry run modified audio")
	}
	applied := r.Run(ctx, albums, Options{CompactPadding: true})
	if applied.Compacted != 1 || applied.Reclaimed != expectedReclaimed || applied.Errors != 0 {
		t.Fatalf("apply result = %+v; want reclaimed=%d", applied, expectedReclaimed)
	}
	afterData := readFile(t, path)
	if int64(len(beforeData)-len(afterData)) != expectedReclaimed {
		t.Fatalf("shrink = %d, want %d", len(beforeData)-len(afterData), expectedReclaimed)
	}
	newTag, newFLAC, _, _ := splitID3ForTest(t, afterData)
	if !bytes.Equal(newTag[10:], textFrame) {
		t.Fatal("non-art ID3v2 frame changed")
	}
	_, afterAudio := parseTestFLAC(t, newFLAC)
	if !bytes.Equal(beforeAudio, afterAudio) {
		t.Fatal("FLAC audio frames changed")
	}
	if !reflect.DeepEqual(tags, readTags(t, path)) {
		t.Fatal("tags changed")
	}
	again := r.Run(ctx, albums, Options{DryRun: true, CompactPadding: true})
	if again.Compacted != 0 || again.Reclaimed != 0 || again.Errors != 0 {
		t.Fatalf("idempotent compact result = %+v", again)
	}
}
