package config

import (
	"net/netip"
	"testing"
)

func TestParseTrustedProxies(t *testing.T) {
	trusts := func(ps []netip.Prefix, addr string) bool {
		a := netip.MustParseAddr(addr)
		for _, p := range ps {
			if p.Contains(a) {
				return true
			}
		}
		return false
	}

	// The default keeps what surl trusted before this was configurable.
	def, err := parseTrustedProxies(DefaultTrustedProxies)
	if err != nil {
		t.Fatalf("the default does not parse: %v", err)
	}
	for _, addr := range []string{"127.0.0.1", "::1", "10.1.2.3", "172.16.5.4",
		"192.168.1.1", "fd00::1", "169.254.1.1", "fe80::1"} {
		if !trusts(def, addr) {
			t.Errorf("the default does not trust %s", addr)
		}
	}
	for _, addr := range []string{"203.0.113.9", "2001:db8::1", "172.32.0.1"} {
		if trusts(def, addr) {
			t.Errorf("the default trusts the public address %s", addr)
		}
	}

	// Addresses, ranges, stray spaces and empty items.
	got, err := parseTrustedProxies(" 192.0.2.10 , 198.51.100.7/24,, 2001:db8::/32 ")
	if err != nil {
		t.Fatal(err)
	}
	for addr, want := range map[string]bool{
		"192.0.2.10": true, "192.0.2.11": false,
		"198.51.100.200": true, "2001:db8::5": true, "203.0.113.9": false,
	} {
		if trusts(got, addr) != want {
			t.Errorf("trusts %s = %v, want %v", addr, !want, want)
		}
	}

	if none, err := parseTrustedProxies("none"); err != nil || len(none) != 0 {
		t.Errorf(`"none" gave %v, %v; want nothing trusted`, none, err)
	}

	// A mistake must stop the service rather than quietly trust less.
	for _, bad := range []string{"10.0.0.0/33", "proxy.example.org", "10.0.0.1, nonsense"} {
		if _, err := parseTrustedProxies(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
