package web

import (
	"net/http/httptest"
	"net/netip"
	"testing"
)

// TestClientIP covers the one reading of X-Forwarded-For that cannot be
// spoofed: in from the right, past the trusted proxies, and no further.
func TestClientIP(t *testing.T) {
	trusted := []netip.Prefix{
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("10.0.0.0/8"),
	}

	for _, tc := range []struct {
		name string
		peer string
		xff  []string
		want string
	}{
		{"direct, no header", "203.0.113.9:4000", nil, "203.0.113.9"},
		{"direct, a forged header is ignored", "203.0.113.9:4000", []string{"198.51.100.1"}, "203.0.113.9"},
		{"one proxy", "127.0.0.1:4000", []string{"203.0.113.9"}, "203.0.113.9"},
		{"one proxy, the client forged an entry to the left", "127.0.0.1:4000",
			[]string{"198.51.100.1, 203.0.113.9"}, "203.0.113.9"},
		{"two proxies", "127.0.0.1:4000", []string{"203.0.113.9, 10.1.2.3"}, "203.0.113.9"},
		{"the header split over two lines", "127.0.0.1:4000",
			[]string{"198.51.100.1", "203.0.113.9, 10.1.2.3"}, "203.0.113.9"},
		{"every hop internal", "127.0.0.1:4000", []string{"10.9.9.9, 10.1.2.3"}, "10.9.9.9"},
		{"garbage stops the walk", "127.0.0.1:4000", []string{"203.0.113.9, bogus, 10.1.2.3"}, "10.1.2.3"},
		{"a trusted peer without a header", "127.0.0.1:4000", nil, "127.0.0.1"},
		{"IPv4-mapped addresses are unmapped", "[::ffff:127.0.0.1]:4000",
			[]string{"::ffff:203.0.113.9"}, "203.0.113.9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/manage/login", nil)
			r.RemoteAddr = tc.peer
			for _, v := range tc.xff {
				r.Header.Add("X-Forwarded-For", v)
			}
			if got, want := clientIP(r, trusted), netip.MustParseAddr(tc.want); got != want {
				t.Errorf("got %s, want %s", got, want)
			}
		})
	}

	// SURL_TRUSTED_PROXIES=none: nothing in front, so no header is believed,
	// not even from loopback.
	r := httptest.NewRequest("POST", "/manage/login", nil)
	r.RemoteAddr = "127.0.0.1:4000"
	r.Header.Set("X-Forwarded-For", "203.0.113.9")
	if got := clientIP(r, nil); got != netip.MustParseAddr("127.0.0.1") {
		t.Errorf("with no trusted proxies the header was believed: got %s", got)
	}
}
