package web

import "testing"

func TestBuildInfo(t *testing.T) {
	const full = "b8be015d3c2a4f1e9a7b6c5d4e3f2a1b0c9d8e7f"
	cases := []struct {
		commit string
		want   buildInfo
	}{
		{full, buildInfo{Rev: "b8be015", URL: sourceRepo + "/commit/" + full}},
		{"", buildInfo{Rev: "dev"}},
		{"dev", buildInfo{Rev: "dev"}},
		{"b8be01", buildInfo{Rev: "dev"}},            // too short to be unambiguous
		{"B8BE015D", buildInfo{Rev: "dev"}},          // git never prints upper case
		{`b8be015"><script>`, buildInfo{Rev: "dev"}}, // not a hash at all
	}
	for _, c := range cases {
		if got := newBuildInfo(c.commit); got != c.want {
			t.Errorf("newBuildInfo(%q) = %+v, want %+v", c.commit, got, c.want)
		}
	}
}
