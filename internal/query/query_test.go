package query

import "testing"

type rec map[string]string

func (r rec) Field(f string) string { return r[f] }

func TestMatch(t *testing.T) {
	r := rec{"artist": "Arctic Monkeys", "album": "AM", "year": "2013", "title": "Do I Wanna Know?", "genre": ""}
	cases := map[string]bool{
		"monkeys":          true,
		"artist:arctic":    true,
		"artist:=am":       false,
		"album:=am":        true,
		"year:2010..2015":  true,
		"year:..2012":      false,
		"year:2014..":      false,
		"title::^Do I":     true,
		"^artist:blur":     true,
		"-album:=am":       false,
		"genre:=":          true,
		"artist:x y:z":     false,
		"unknown:whatever": false,
	}
	for in, want := range cases {
		q, err := Parse([]string{in}, "artist", "album", "title")
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if got := q.Match(r); got != want {
			t.Errorf("%s: got %v, want %v", in, got, want)
		}
	}
	q, _ := Parse([]string{"arctic", "year:2013"}, "artist")
	if !q.Match(r) {
		t.Error("AND of matching terms failed")
	}
	if _, err := Parse([]string{"title::("}); err == nil {
		t.Error("bad regex accepted")
	}
}
