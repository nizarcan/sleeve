package split

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/htmlindex"

	"github.com/nizarcan/sleeve/internal/text"
)

type Cue struct {
	Performer, Title, Genre string
	Year                    int
	Files                   []string
	Tracks                  []Track
}

type Track struct {
	Num       int
	File      string
	Title     string
	Performer string
	ISRC      string
	Frames    int // INDEX 01 position in 1/75 s
}

var indexRe = regexp.MustCompile(`^(\d+):(\d+):(\d+)$`)

// ParseCue decodes a cue sheet in the given encoding ("" or "utf-8", or any
// WHATWG label such as "windows-1251").
func ParseCue(data []byte, encoding string) (*Cue, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	content := string(data)
	if encoding != "" && !strings.EqualFold(encoding, "utf-8") && !strings.EqualFold(encoding, "utf8") {
		enc, err := htmlindex.Get(encoding)
		if err != nil {
			return nil, fmt.Errorf("unknown encoding %q", encoding)
		}
		out, err := enc.NewDecoder().Bytes(data)
		if err != nil {
			return nil, err
		}
		content = string(out)
	} else if !utf8.Valid(data) {
		return nil, fmt.Errorf("cue sheet is not UTF-8; pass --encoding (e.g. windows-1251, windows-1252, shift_jis)")
	}

	c := &Cue{}
	var file string
	var cur *Track
	for _, line := range strings.Split(content, "\n") {
		cmd, rest := field(strings.TrimSpace(line))
		switch strings.ToUpper(cmd) {
		case "FILE":
			name, _ := value(rest)
			file = name
			if !slices.Contains(c.Files, name) {
				c.Files = append(c.Files, name)
			}
		case "TRACK":
			num, kind := field(rest)
			if strings.ToUpper(strings.TrimSpace(kind)) != "AUDIO" {
				cur = nil
				continue
			}
			n, _ := strconv.Atoi(num)
			c.Tracks = append(c.Tracks, Track{Num: n, File: file, Frames: -1})
			cur = &c.Tracks[len(c.Tracks)-1]
		case "TITLE":
			v, _ := value(rest)
			if cur != nil {
				cur.Title = v
			} else {
				c.Title = v
			}
		case "PERFORMER":
			v, _ := value(rest)
			if cur != nil {
				cur.Performer = v
			} else {
				c.Performer = v
			}
		case "ISRC":
			if cur != nil {
				cur.ISRC, _ = value(rest)
			}
		case "INDEX":
			num, pos := field(rest)
			m := indexRe.FindStringSubmatch(strings.TrimSpace(pos))
			if cur == nil || num != "01" || m == nil {
				continue
			}
			mm, _ := strconv.Atoi(m[1])
			ss, _ := strconv.Atoi(m[2])
			ff, _ := strconv.Atoi(m[3])
			cur.Frames = (mm*60+ss)*75 + ff
		case "REM":
			key, v := field(rest)
			v, _ = value(v)
			if cur != nil {
				continue
			}
			switch strings.ToUpper(key) {
			case "GENRE":
				c.Genre = v
			case "DATE":
				c.Year = text.Year(v)
			}
		}
	}
	if len(c.Tracks) == 0 {
		return nil, fmt.Errorf("cue sheet lists no audio tracks")
	}
	for _, t := range c.Tracks {
		if t.Frames < 0 {
			return nil, fmt.Errorf("track %d has no INDEX 01", t.Num)
		}
	}
	return c, nil
}

func field(s string) (string, string) {
	s = strings.TrimSpace(s)
	i := strings.IndexAny(s, " \t")
	if i < 0 {
		return s, ""
	}
	return s[:i], strings.TrimSpace(s[i+1:])
}

// value returns a possibly quoted value and what follows it.
func value(s string) (string, string) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, `"`) {
		if end := strings.LastIndex(s, `"`); end > 0 {
			return s[1:end], strings.TrimSpace(s[end+1:])
		}
		return strings.Trim(s, `"`), ""
	}
	// Unquoted FILE names keep spaces; the last word is the file type.
	if i := strings.LastIndexAny(s, " \t"); i > 0 {
		switch strings.ToUpper(s[i+1:]) {
		case "WAVE", "MP3", "AIFF", "BINARY", "MOTOROLA", "FLAC":
			return strings.TrimSpace(s[:i]), s[i+1:]
		}
	}
	return s, ""
}
