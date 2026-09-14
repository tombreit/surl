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

	// A client inside a trusted range can forge whatever sits to its left. That
	// is why a range users sign in from must never be trusted: here 10.1.2.3 is
	// a client, and its made-up entry is what comes back.
	forged := httptest.NewRequest("POST", "/manage/login", nil)
	forged.RemoteAddr = "127.0.0.1:4000"
	forged.Header.Set("X-Forwarded-For", "198.51.100.1, 10.1.2.3")
	loopbackOnly := []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
	if got := clientIP(forged, loopbackOnly); got != netip.MustParseAddr("10.1.2.3") {
		t.Errorf("with only loopback trusted, the client's forged entry was believed: got %s", got)
	}

	// The warning for a proxy missing from the list: the header came from a
	// peer that is not trusted. No header, or a trusted peer, is no warning.
	for _, tc := range []struct {
		peer, xff string
		want      bool
	}{
		{"10.88.0.1:4000", "10.1.2.3", true},
		{"127.0.0.1:4000", "10.1.2.3", false},
		{"10.88.0.1:4000", "", false},
	} {
		r := httptest.NewRequest("POST", "/manage/login", nil)
		r.RemoteAddr = tc.peer
		if tc.xff != "" {
			r.Header.Set("X-Forwarded-For", tc.xff)
		}
		if _, got := forwardedByUntrustedPeer(r, loopbackOnly); got != tc.want {
			t.Errorf("peer %s, header %q: warned = %v, want %v", tc.peer, tc.xff, got, tc.want)
		}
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
