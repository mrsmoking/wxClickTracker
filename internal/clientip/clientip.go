// Package clientip resolves the real client address behind trusted reverse
// proxies (HAProxy) without letting clients spoof it via X-Forwarded-For.
package clientip

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// Resolver extracts the client IP from a request.
type Resolver struct {
	trusted []netip.Prefix
}

// New returns a Resolver that honours X-Forwarded-For only when the direct
// peer, and every hop after the client, is inside one of the trusted prefixes.
func New(trusted []netip.Prefix) Resolver {
	return Resolver{trusted: trusted}
}

func (r Resolver) isTrusted(a netip.Addr) bool {
	for _, p := range r.trusted {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// ClientIP returns the client address, or an invalid Addr if none can be
// determined.
//
// XFF is walked right to left: each proxy appends the address it received the
// request from, so the rightmost entries are written by our infrastructure and
// the leftmost by the client (and thus untrustworthy). The first untrusted
// address from the right is the client.
func (r Resolver) ClientIP(req *http.Request) netip.Addr {
	peer := remoteAddr(req.RemoteAddr)
	if !peer.IsValid() || !r.isTrusted(peer) {
		return peer
	}

	hops := forwardedFor(req.Header.Values("X-Forwarded-For"))
	client := peer
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(hops[i])
		if err != nil {
			// Garbage in the chain: stop at the last address we could trust.
			break
		}
		a = a.Unmap()
		client = a
		if !r.isTrusted(a) {
			break
		}
	}
	return client
}

func remoteAddr(s string) netip.Addr {
	host, _, err := net.SplitHostPort(s)
	if err != nil {
		host = s
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	return a.Unmap()
}

// forwardedFor flattens possibly repeated XFF headers into a list of hops,
// stripping ports and IPv6 brackets some proxies add.
func forwardedFor(values []string) []string {
	var hops []string
	for _, v := range values {
		for _, h := range strings.Split(v, ",") {
			h = strings.TrimSpace(h)
			if h == "" {
				continue
			}
			if host, _, err := net.SplitHostPort(h); err == nil {
				h = host
			}
			hops = append(hops, strings.Trim(h, "[]"))
		}
	}
	return hops
}

// Truncate anonymises an address for storage: IPv4 to /24, IPv6 to /48.
func Truncate(a netip.Addr) netip.Addr {
	if !a.IsValid() {
		return a
	}
	a = a.Unmap() // ::ffff:1.2.3.4 is IPv4; a /48 mask would zero it entirely
	bits := 48
	if a.Is4() {
		bits = 24
	}
	p, err := a.Prefix(bits)
	if err != nil {
		return netip.Addr{}
	}
	return p.Addr()
}
