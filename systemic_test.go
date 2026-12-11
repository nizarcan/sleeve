package main

import "testing"

func TestSystemic(t *testing.T) {
	cases := []struct {
		errors, attempted int
		want              bool
	}{
		{0, 0, false},
		{1, 600, false},
		{4, 10, false},
		{5, 50, true},
		{5, 51, false},
		{300, 1100, true},
	}
	for _, c := range cases {
		if got := systemic(c.errors, c.attempted); got != c.want {
			t.Errorf("systemic(%d, %d) = %v", c.errors, c.attempted, got)
		}
	}
}
