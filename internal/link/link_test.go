package link

import (
	"encoding/base64"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"
)

var (
	testKey  = []byte("0123456789abcdef0123456789abcdef")
	otherKey = []byte("fedcba9876543210fedcba9876543210")
	testTime = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
)

func validParams() Params {
	return Params{
		AccountID:   1042,
		ContactID:   99812331,
		MessageID:   5510023,
		Channel:     ChannelEmail,
		GeneratedAt: testTime,
		Target:      "https://some-business.com/my-awesome-product?utm_source=mail&x=1#top",
	}
}

func mustSign(t *testing.T, p Params) string {
	t.Helper()
	q, err := Sign("k1", testKey, p)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

// replaceParam swaps one parameter value in a raw query, keeping order.
func replaceParam(raw, name, val string) string {
	parts := strings.Split(raw, "&")
	for i, p := range parts {
		if strings.HasPrefix(p, name+"=") {
			parts[i] = name + "=" + val
		}
	}
	return strings.Join(parts, "&")
}

func TestRoundTrip(t *testing.T) {
	p := validParams()
	v := NewVerifier(map[string][]byte{"k1": testKey}, false)
	l, err := v.Parse(mustSign(t, p))
	if err != nil {
		t.Fatal(err)
	}
	want := Link{
		Version: 1, KeyID: "k1", AccountID: 1042, ContactID: 99812331, MessageID: 5510023,
		Channel: ChannelEmail, GeneratedAt: testTime, Target: p.Target,
	}
	if l != want {
		t.Fatalf("got %+v\nwant %+v", l, want)
	}
}

func TestSignatureIsCompact(t *testing.T) {
	q, _ := url.ParseQuery(mustSign(t, validParams()))
	if got := len(q.Get("s")); got != sigChars {
		t.Fatalf("signature length %d, want %d", got, sigChars)
	}
}

func TestParamOrderDoesNotMatter(t *testing.T) {
	raw := mustSign(t, validParams())
	parts := strings.Split(raw, "&")
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	v := NewVerifier(map[string][]byte{"k1": testKey}, false)
	if _, err := v.Parse(strings.Join(parts, "&")); err != nil {
		t.Fatalf("reordered params rejected: %v", err)
	}
}

func TestExtraParamsIgnored(t *testing.T) {
	// Mail clients and gateways sometimes append their own parameters.
	v := NewVerifier(map[string][]byte{"k1": testKey}, false)
	if _, err := v.Parse(mustSign(t, validParams()) + "&utm_x=1"); err != nil {
		t.Fatalf("extra param rejected: %v", err)
	}
}

func TestTampering(t *testing.T) {
	raw := mustSign(t, validParams())
	evil := EncodeTarget("https://evil.example/login")
	v := NewVerifier(map[string][]byte{"k1": testKey, "k2": otherKey}, false)

	tests := []struct {
		name  string
		query string
		want  error
	}{
		{"swap target", replaceParam(raw, "u", evil), ErrBadSignature},
		{"swap account", replaceParam(raw, "a", "1043"), ErrBadSignature},
		{"swap contact", replaceParam(raw, "c", "1"), ErrBadSignature},
		{"swap message", replaceParam(raw, "m", "1"), ErrBadSignature},
		{"swap channel", replaceParam(raw, "ch", "s"), ErrBadSignature},
		{"swap time", replaceParam(raw, "t", "1"), ErrBadSignature},
		{"leading zero id", replaceParam(raw, "a", "01042"), ErrBadSignature},
		{"other known key id", replaceParam(raw, "k", "k2"), ErrBadSignature},
		{"unknown key id", replaceParam(raw, "k", "k9"), ErrUnknownKey},
		{"one-char sig", replaceParam(raw, "s", "x"), ErrBadSignature},
		{"short sig", replaceParam(raw, "s", "abc"), ErrBadSignature},
		{"garbage sig", replaceParam(raw, "s", strings.Repeat("!", sigChars)), ErrBadSignature},
		{"flipped sig char", flipLastSigChar(raw), ErrBadSignature},
		{"duplicate target", raw + "&u=" + evil, ErrMalformed},
		{"missing sig", strings.Split(raw, "&s=")[0], ErrMalformed},
		{"version 2", replaceParam(raw, "v", "2"), ErrUnsupportedVersion},
		{"no version", "foo=bar", ErrMalformed},
		{"bad escape", raw + "&x=%zz", ErrMalformed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := v.Parse(tt.query); !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

func flipLastSigChar(raw string) string {
	i := strings.Index(raw, "&s=") + 3 + sigChars - 1
	c := byte('A')
	if raw[i] == 'A' {
		c = 'B'
	}
	return raw[:i] + string(c) + raw[i+1:]
}

func TestKeyRotation(t *testing.T) {
	q1, _ := Sign("k1", testKey, validParams())
	q2, _ := Sign("k2", otherKey, validParams())
	v := NewVerifier(map[string][]byte{"k1": testKey, "k2": otherKey}, false)
	for _, q := range []string{q1, q2} {
		if _, err := v.Parse(q); err != nil {
			t.Fatalf("valid link rejected during rotation: %v", err)
		}
	}
	retired := NewVerifier(map[string][]byte{"k2": otherKey}, false)
	if _, err := retired.Parse(q1); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("retired key accepted: %v", err)
	}
}

func TestVerifierCopiesKeys(t *testing.T) {
	keys := map[string][]byte{"k1": append([]byte(nil), testKey...)}
	v := NewVerifier(keys, false)
	keys["k1"][0] ^= 0xff
	if _, err := v.Parse(mustSign(t, validParams())); err != nil {
		t.Fatalf("verifier affected by caller mutating keys: %v", err)
	}
}

func TestSignRejectsBadInput(t *testing.T) {
	tests := []struct {
		name  string
		keyID string
		mod   func(*Params)
	}{
		{"bad key id", "K1", func(*Params) {}},
		{"long key id", "abcdefghi", func(*Params) {}},
		{"javascript target", "k1", func(p *Params) { p.Target = "javascript:alert(1)" }},
		{"relative target", "k1", func(p *Params) { p.Target = "/path" }},
		{"unknown channel", "k1", func(p *Params) { p.Channel = "fax" }},
		{"unknown v0 channel", "k1", func(p *Params) { p.Channel = ChannelUnknown }},
		{"no time", "k1", func(p *Params) { p.GeneratedAt = time.Time{} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := validParams()
			tt.mod(&p)
			if _, err := Sign(tt.keyID, testKey, p); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestValidateTarget(t *testing.T) {
	ok := []string{
		"https://some-business.com/my-awesome-product",
		"http://example.com",
		"HTTPS://Example.COM/a?b=c#d",
		"https://xn--80ak6aa92e.com/path",
		"https://example.com:8443/p?q=%20x",
		"https://[2001:db8::1]/p",
	}
	bad := []string{
		"",
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"ftp://example.com/file",
		"//evil.example/path",
		"/relative",
		"https://",
		"https://trusted.com@evil.example/",
		"https://example.com/a b",
		"https://example.com/\r\nSet-Cookie:x=1",
		"https://example.com/\x00",
		"https:example.com",
		"https://example.com/" + strings.Repeat("a", MaxTargetLen),
	}
	for _, s := range ok {
		if err := ValidateTarget(s); err != nil {
			t.Errorf("ValidateTarget(%q) = %v, want ok", s, err)
		}
	}
	for _, s := range bad {
		if err := ValidateTarget(s); err == nil {
			t.Errorf("ValidateTarget(%q) = nil, want error", s)
		}
	}
}

func TestSignedLinkWithBadTargetStillRejected(t *testing.T) {
	// Defence in depth: even a correctly signed link must not redirect to a
	// dangerous target (e.g. transformer bug or leaked key).
	a, c, m, ch, ts := "1", "2", "3", "e", "1796637600"
	u := EncodeTarget("javascript:alert(1)")
	s := base64.RawURLEncoding.EncodeToString(mac(testKey, canonical("k1", a, c, m, ch, ts, u)))
	q := "v=1&k=k1&a=" + a + "&c=" + c + "&m=" + m + "&ch=" + ch + "&t=" + ts + "&u=" + u + "&s=" + s
	v := NewVerifier(map[string][]byte{"k1": testKey}, false)
	if _, err := v.Parse(q); !errors.Is(err, ErrMalformed) {
		t.Fatalf("err = %v, want ErrMalformed", err)
	}
}

func TestLegacy(t *testing.T) {
	target := "https://some-business.com/my-awesome-product?a=1&b=~~~"
	std := base64.StdEncoding.EncodeToString([]byte(target)) // contains '+', '/', '='
	if !strings.ContainsAny(std, "+/=") {
		t.Fatal("test target should exercise +, / or = in standard base64")
	}

	tests := []struct {
		name  string
		query string
	}{
		{"escaped std base64", "account=1&contact=2&link=" + url.QueryEscape(std)},
		{"raw std base64, + becomes space", "account=1&contact=2&link=" + std},
		{"base64url no padding", "account=1&contact=2&link=" + base64.RawURLEncoding.EncodeToString([]byte(target))},
	}
	on := NewVerifier(map[string][]byte{"k1": testKey}, true)
	off := NewVerifier(map[string][]byte{"k1": testKey}, false)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l, err := on.Parse(tt.query)
			if err != nil {
				t.Fatal(err)
			}
			if l.Version != 0 || l.AccountID != 1 || l.ContactID != 2 || l.Target != target || l.Channel != ChannelUnknown {
				t.Fatalf("got %+v", l)
			}
			if _, err := off.Parse(tt.query); !errors.Is(err, ErrLegacyDisabled) {
				t.Fatalf("legacy disabled: err = %v", err)
			}
		})
	}

	evil := "account=1&contact=2&link=" + base64.StdEncoding.EncodeToString([]byte("javascript:alert(1)"))
	if _, err := on.Parse(evil); !errors.Is(err, ErrMalformed) {
		t.Fatalf("legacy dangerous target: err = %v", err)
	}
	if _, err := on.Parse("account=x&contact=2&link=" + std); !errors.Is(err, ErrMalformed) {
		t.Fatalf("legacy bad account: err = %v", err)
	}
}

func TestParseChannel(t *testing.T) {
	for in, want := range map[string]Channel{"e": ChannelEmail, "sms": ChannelSMS, "w": ChannelWhatsApp} {
		if got, err := ParseChannel(in); err != nil || got != want {
			t.Errorf("ParseChannel(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := ParseChannel("fax"); err == nil {
		t.Error("expected error for unknown channel")
	}
}

func FuzzParse(f *testing.F) {
	q, _ := Sign("k1", testKey, validParams())
	f.Add(q)
	f.Add("account=1&contact=2&link=aHR0cHM6Ly9leGFtcGxlLmNvbQ")
	f.Add("v=1&k=k1")
	v := NewVerifier(map[string][]byte{"k1": testKey}, true)
	f.Fuzz(func(t *testing.T, raw string) {
		l, err := v.Parse(raw)
		if err != nil {
			return
		}
		// Anything accepted must be safe to redirect to.
		if verr := ValidateTarget(l.Target); verr != nil {
			t.Fatalf("accepted unsafe target %q: %v", l.Target, verr)
		}
	})
}

func BenchmarkParseV1(b *testing.B) {
	q, _ := Sign("k1", testKey, validParams())
	v := NewVerifier(map[string][]byte{"k1": testKey}, false)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := v.Parse(q); err != nil {
			b.Fatal(err)
		}
	}
}
