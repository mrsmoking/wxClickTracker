package clientip

import (
	"context"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestClientIP(t *testing.T) {
	r := New([]netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("::1/128"),
	})
	tests := []struct {
		name   string
		remote string
		xff    []string
		want   string
	}{
		{"direct client, no xff", "203.0.113.5:4000", nil, "203.0.113.5"},
		{"direct client spoofing xff", "203.0.113.5:4000", []string{"1.2.3.4"}, "203.0.113.5"},
		{"behind haproxy", "10.0.0.2:5000", []string{"198.51.100.7"}, "198.51.100.7"},
		{"client-supplied junk on the left", "10.0.0.2:5000", []string{"1.2.3.4, 198.51.100.7"}, "198.51.100.7"},
		{"two trusted hops", "10.0.0.2:5000", []string{"198.51.100.7, 10.0.0.9"}, "198.51.100.7"},
		{"repeated headers", "10.0.0.2:5000", []string{"1.2.3.4", "198.51.100.7"}, "198.51.100.7"},
		{"ipv6 client with brackets and port", "10.0.0.2:5000", []string{"[2001:db8::1]:443"}, "2001:db8::1"},
		{"ipv4-mapped peer", "[::ffff:10.0.0.2]:5000", []string{"198.51.100.7"}, "198.51.100.7"},
		{"garbage in chain stops walk", "10.0.0.2:5000", []string{"198.51.100.7, nonsense"}, "10.0.0.2"},
		{"all trusted, take leftmost", "10.0.0.2:5000", []string{"10.1.1.1, 10.0.0.9"}, "10.1.1.1"},
		{"trusted peer, empty xff", "10.0.0.2:5000", nil, "10.0.0.2"},
		{"ipv6 loopback proxy", "[::1]:5000", []string{"198.51.100.7"}, "198.51.100.7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(context.Background(), "GET", "/click", nil)
			req.RemoteAddr = tt.remote
			for _, v := range tt.xff {
				req.Header.Add("X-Forwarded-For", v)
			}
			if got := r.ClientIP(req); got.String() != tt.want {
				t.Fatalf("got %s, want %s", got, tt.want)
			}
		})
	}
}

func TestTruncate(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.57":               "203.0.113.0",
		"2001:db8:abcd:1234:5678::1": "2001:db8:abcd::",
		"::ffff:203.0.113.57":        "203.0.113.0",
	} {
		if got := Truncate(netip.MustParseAddr(in)); got.String() != want {
			t.Errorf("Truncate(%s) = %s, want %s", in, got, want)
		}
	}
	if Truncate(netip.Addr{}).IsValid() {
		t.Error("invalid in, valid out")
	}
}
