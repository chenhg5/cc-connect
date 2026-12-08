package core

import "testing"

func TestAllowListExclusions(t *testing.T) {
	cases := []struct {
		list, id string
		want     bool
	}{
		{"", "a", true},
		{"*", "a", true},
		{"a,b", "a", true},
		{"a,b", "c", false},
		{"A", "a", true},
		{"!x,!y", "a", true},
		{"!x,!y", "x", false},
		{"*,!x", "a", true},
		{"*,!x", "x", false},
		{"a,!a", "a", false},
		{"a,b,!c", "c", false},
		{"a,b,!c", "d", false},
		{" !X ", "x", false},
		{"a,,b", "b", true},
		{"!", "a", true},
	}
	for _, c := range cases {
		if got := AllowList(c.list, c.id); got != c.want {
			t.Errorf("AllowList(%q, %q) = %v, want %v", c.list, c.id, got, c.want)
		}
	}
}
