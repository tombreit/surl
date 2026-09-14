package web

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// clientIP returns the address the request really came from.
//
// This is used only to throttle failed sign-ins per source address. Restricting
// who may reach the backend at all is the reverse proxy's job, not this
// program's.
//
// Every proxy appends the address it took the connection from to
// X-Forwarded-For, so the entries on the right were written by proxies surl
// trusts, and anything left of the first untrusted entry may have been made up
// by the client. Walking in from the right and stopping at the first address
// that is not a trusted proxy is therefore the one reading that cannot be
// spoofed, however many proxies are in the chain — reading the leftmost entry
// instead is the classic X-Forwarded-For hole. The header is honoured at all
// only when the immediate peer is itself trusted, so reaching this process
// directly does not let anyone invent an address.
//
// trusted comes from SURL_TRUSTED_PROXIES.
func clientIP(r *http.Request, trusted []netip.Prefix) netip.Addr {
	peer := peerIP(r)
	if !isTrusted(peer, trusted) {
		return peer
	}

	// A header repeated on several lines is one list, in order.
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")

	client := peer
	for i := len(hops) - 1; i >= 0; i-- {
		ip, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			// Something that is not an address, or no header at all. Nothing
			// to its left can be vouched for, so the last hop that could be is
			// the answer.
			break
		}
		client = ip.Unmap()
		if !isTrusted(client, trusted) {
			break
		}
	}
	return client
}

// isTrusted reports whether ip is one of the proxies whose X-Forwarded-For
// entries may be believed.
func isTrusted(ip netip.Addr, trusted []netip.Prefix) bool {
	if !ip.IsValid() {
		return false
	}
	for _, p := range trusted {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// forwardedByUntrustedPeer reports the peer when a request carries
// X-Forwarded-For but came from an address that is not a trusted proxy.
//
// The header is ignored then, which is right for a client that wrote it
// itself. But a real proxy that is missing from SURL_TRUSTED_PROXIES looks the
// same, and there every sign-in failure is counted against the proxy's own
// address: five mistakes by anyone lock everyone out. Saying so is the only
// way that gets noticed before it happens.
func forwardedByUntrustedPeer(r *http.Request, trusted []netip.Prefix) (netip.Addr, bool) {
	if r.Header.Get("X-Forwarded-For") == "" {
		return netip.Addr{}, false
	}
	peer := peerIP(r)
	return peer, !isTrusted(peer, trusted)
}

func peerIP(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip, _ := netip.ParseAddr(host)
	return ip.Unmap()
}
