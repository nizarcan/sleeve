// Package query implements beets-style queries:
//
//	word            accent- and case-insensitive substring of any default field
//	field:value     accent- and case-insensitive substring
//	field:=value    accent- and case-insensitive equality ("field:=" matches empty)
//	field::regex    regular expression
//	field:1990..1999, field:..3, field:300..   numeric range
//	^term, -term    negation
//	clause1 , clause2   OR between ANDed clauses
//
// Terms within a clause are ANDed; clauses separated by "," are ORed.
package query

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/nizarcan/sleeve/internal/text"
)

type Getter interface{ Field(string) string }

type term struct {
	field string
	neg   bool
	match func(string) bool
}

type Query struct {
	clauses  [][]term
	defaults []string
}

func Parse(args []string, defaults ...string) (*Query, error) {
	q := &Query{defaults: defaults}
	var cur []term
	flush := func() {
		if len(cur) > 0 {
			q.clauses = append(q.clauses, cur)
			cur = nil
		}
	}
	for _, raw := range args {
		if raw == "" {
			continue
		}
		if raw == "," {
			flush()
			continue
		}
		t := term{}
		if raw[0] == '^' || raw[0] == '-' && len(raw) > 1 {
			t.neg = true
			raw = raw[1:]
		}
		field, val, hasField := strings.Cut(raw, ":")
		if !hasField || !validField(field) {
			field, val = "", raw
		}
		t.field = strings.ToLower(field)
		m, err := matcher(val)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", raw, err)
		}
		t.match = m
		cur = append(cur, t)
	}
	flush()
	return q, nil
}

var fieldRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func validField(s string) bool { return fieldRe.MatchString(s) }

func matcher(val string) (func(string) bool, error) {
	switch {
	case strings.HasPrefix(val, ":"):
		re, err := regexp.Compile(val[1:])
		if err != nil {
			return nil, err
		}
		return re.MatchString, nil
	case strings.HasPrefix(val, "="):
		want := text.Fold(val[1:])
		return func(s string) bool { return text.Fold(s) == want }, nil
	}
	if lo, hi, ok := strings.Cut(val, ".."); ok {
		l, lerr := parseBound(lo)
		h, herr := parseBound(hi)
		if lerr == nil && herr == nil && (lo != "" || hi != "") {
			return func(s string) bool {
				n, err := strconv.ParseFloat(s, 64)
				if err != nil {
					return false
				}
				return (lo == "" || n >= l) && (hi == "" || n <= h)
			}, nil
		}
	}
	want := text.Fold(val)
	return func(s string) bool { return strings.Contains(text.Fold(s), want) }, nil
}

func parseBound(s string) (float64, error) {
	if s == "" {
		return 0, nil
	}
	return strconv.ParseFloat(s, 64)
}

func (q *Query) Empty() bool { return q == nil || len(q.clauses) == 0 }

func (q *Query) Match(g Getter) bool {
	if q.Empty() {
		return true
	}
	for _, clause := range q.clauses {
		if q.matchClause(clause, g) {
			return true
		}
	}
	return false
}

func (q *Query) matchClause(terms []term, g Getter) bool {
	for _, t := range terms {
		var ok bool
		if t.field == "" {
			for _, f := range q.defaults {
				if t.match(g.Field(f)) {
					ok = true
					break
				}
			}
		} else {
			ok = t.match(g.Field(t.field))
		}
		if ok == t.neg {
			return false
		}
	}
	return true
}

func Filter[T Getter](q *Query, in []T) []T {
	if q.Empty() {
		return in
	}
	var out []T
	for _, v := range in {
		if q.Match(v) {
			out = append(out, v)
		}
	}
	return out
}
