package text

import "testing"

func TestSimilarity(t *testing.T) {
	cases := []struct {
		a, b string
		min  float64
	}{
		{"Beyoncé", "Beyonce", 1},
		{"AM", "A.M.", 1},
		{"Random Access Memories", "Random Access Memories (10th Anniversary Edition)", 1},
		{"The Beatles", "Beatles, The", 1},
		{"Get Lucky", "Get Lucky (feat. Pharrell Williams)", 1},
		{"Kendrick Lamar", "Kendrick Lamar feat. SZA", 1},
	}
	for _, c := range cases {
		if got := Similarity(c.a, c.b); got < c.min {
			t.Errorf("Similarity(%q, %q) = %.2f, want >= %.2f", c.a, c.b, got, c.min)
		}
	}
	if got := Similarity("Muse", "Blur"); got > 0.5 {
		t.Errorf("unrelated names too similar: %.2f", got)
	}
}

func TestNumPairYear(t *testing.T) {
	if n, tot := NumPair("03/12"); n != 3 || tot != 12 {
		t.Errorf("NumPair = %d/%d", n, tot)
	}
	if n, tot := NumPair("7"); n != 7 || tot != 0 {
		t.Errorf("NumPair = %d/%d", n, tot)
	}
	if y := Year("2008-04-21"); y != 2008 {
		t.Errorf("Year = %d", y)
	}
	if y := Year(""); y != 0 {
		t.Errorf("Year = %d", y)
	}
}
