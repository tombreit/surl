package main

import "testing"

func TestPickVersion(t *testing.T) {
	const pseudo = "v0.0.0-20260911000000-6c9d3fe12345+dirty"
	for _, tc := range []struct{ ldflag, stamped, want string }{
		{"v1.2.0", pseudo, "v1.2.0"}, // the container build's value wins
		{"", pseudo, pseudo},         // a build between tags, uncommitted changes and all
		{"", "v1.2.0", "v1.2.0"},     // a build at a tag
		{"", "(devel)", "dev"},       // go run: nothing recorded
		{"", "", "dev"},
	} {
		if got := pickVersion(tc.ldflag, tc.stamped); got != tc.want {
			t.Errorf("pickVersion(%q, %q) = %q, want %q", tc.ldflag, tc.stamped, got, tc.want)
		}
	}
}
