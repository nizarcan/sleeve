package text

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Normalize folds case, strips accents and drops everything but letters and digits.
func Normalize(s string) string {
	var b strings.Builder
	for _, r := range norm.NFKD.String(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

var (
	bracketed   = regexp.MustCompile(`\s*[\(\[\{][^\)\]\}]*[\)\]\}]`)
	featuring   = regexp.MustCompile(`(?i)\s+(feat\.?|ft\.?|featuring|with)\s+.*$`)
	leadingThe  = regexp.MustCompile(`(?i)^the\s+`)
	trailingThe = regexp.MustCompile(`(?i),\s*the$`)
)

// Simplify removes edition/featuring decorations and leading articles.
func Simplify(s string) string {
	s = bracketed.ReplaceAllString(s, "")
	s = featuring.ReplaceAllString(s, "")
	s = trailingThe.ReplaceAllString(s, "")
	s = leadingThe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// Similarity is the best of the raw and simplified normalized edit ratios.
func Similarity(a, b string) float64 {
	r := Ratio(Normalize(a), Normalize(b))
	if r == 1 {
		return r
	}
	return max(r, Ratio(Normalize(Simplify(a)), Normalize(Simplify(b))))
}

// Ratio is 1 - levenshtein/maxlen over runes.
func Ratio(a, b string) float64 {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 && len(rb) == 0 {
		return 1
	}
	if len(ra) == 0 || len(rb) == 0 {
		return 0
	}
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return 1 - float64(prev[len(rb)])/float64(max(len(ra), len(rb)))
}

// NumPair parses "3", "3/12" or "03 of 12".
func NumPair(s string) (n, total int) {
	s = strings.TrimSpace(s)
	a, b, ok := strings.Cut(s, "/")
	if !ok {
		a, b, _ = strings.Cut(s, " of ")
	}
	n, _ = strconv.Atoi(strings.TrimSpace(a))
	total, _ = strconv.Atoi(strings.TrimSpace(b))
	return
}

var yearRe = regexp.MustCompile(`\b(\d{4})\b`)

func Year(s string) int {
	m := yearRe.FindStringSubmatch(s)
	if m == nil {
		return 0
	}
	y, _ := strconv.Atoi(m[1])
	return y
}
