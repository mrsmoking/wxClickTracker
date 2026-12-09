package enrich

import (
	"net/netip"
	"testing"
	"time"

	"github.com/mrsmoking/wxClickTracker/internal/event"
)

const (
	uaIPhoneSafari  = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1"
	uaIPhoneGmail   = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148"
	uaAndroidChrome = "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36"
	uaAndroidTablet = "Mozilla/5.0 (Linux; Android 13; SM-X710) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	uaIPad          = "Mozilla/5.0 (iPad; CPU OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1"
	uaWinEdge       = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36 Edg/131.0.0.0"
	uaMacFirefox    = "Mozilla/5.0 (Macintosh; Intel Mac OS X 14.1; rv:133.0) Gecko/20100101 Firefox/133.0"
	uaMacSafari     = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.1 Safari/605.1.15"
	uaLinuxChrome   = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	uaSamsung       = "Mozilla/5.0 (Linux; Android 14; SM-S918B) AppleWebKit/537.36 (KHTML, like Gecko) SamsungBrowser/25.0 Chrome/121.0.0.0 Mobile Safari/537.36"
	uaWhatsApp      = "WhatsApp/2.24.1.6 A"
	uaGoogleBot     = "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)"
	uaCurl          = "curl/8.7.1"
	uaHeadless      = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/120.0.0.0 Safari/537.36"
	uaMimecast      = "Mozilla/5.0 (compatible; Mimecast URL Protect)"
)

func TestParseUA(t *testing.T) {
	const (
		uaIPhoneFacebook  = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 [FBAN/FBIOS;FBAV/490.0.0.43.109;FBBV/662307837;FBDV/iPhone15,3;FBMD/iPhone;FBSN/iOS;FBSV/18.1;FBSS/3;FBCR/;FBID/phone;FBLC/en_US;FBOP/80]"
		uaIPhoneInstagram = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Instagram 357.0.0.25.101 (iPhone15,3; iOS 18_1; en_US; en; scale=3.00; 1290x2796; 650367214)"
		uaIPhoneGoogleApp = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) GSA/340.0.689995108 Mobile/15E148 Safari/604.1"
		uaAndroidWebView  = "Mozilla/5.0 (Linux; Android 14; Pixel 8 Build/AP2A.240805.005; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/131.0.6778.39 Mobile Safari/537.36"
		uaChromeOS        = "Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	)
	tests := []struct {
		name string
		ua   string
		want UA
	}{
		{"iphone safari", uaIPhoneSafari, UA{DeviceMobile, "iOS", "Mobile Safari"}},
		// Mail apps and social apps open links in their own WebViews: the
		// main reason for a real parser over a hand-written one.
		{"iphone gmail webview", uaIPhoneGmail, UA{DeviceMobile, "iOS", "Mobile Safari UI/WKWebView"}},
		{"iphone facebook", uaIPhoneFacebook, UA{DeviceMobile, "iOS", "Facebook"}},
		{"iphone instagram", uaIPhoneInstagram, UA{DeviceMobile, "iOS", "Instagram"}},
		{"iphone google app", uaIPhoneGoogleApp, UA{DeviceMobile, "iOS", "Google"}},
		{"android chrome", uaAndroidChrome, UA{DeviceMobile, "Android", "Chrome Mobile"}},
		{"android webview", uaAndroidWebView, UA{DeviceMobile, "Android", "Chrome Mobile WebView"}},
		{"android tablet", uaAndroidTablet, UA{DeviceTablet, "Android", "Chrome"}},
		{"samsung internet", uaSamsung, UA{DeviceMobile, "Android", "Samsung Internet"}},
		{"ipad", uaIPad, UA{DeviceTablet, "iOS", "Mobile Safari"}},
		{"windows edge", uaWinEdge, UA{DeviceDesktop, "Windows", "Edge"}},
		{"mac firefox", uaMacFirefox, UA{DeviceDesktop, "Mac OS X", "Firefox"}},
		{"mac safari", uaMacSafari, UA{DeviceDesktop, "Mac OS X", "Safari"}},
		{"linux chrome", uaLinuxChrome, UA{DeviceDesktop, "Linux", "Chrome"}},
		{"chromeos", uaChromeOS, UA{DeviceDesktop, "Chrome OS", "Chrome"}},
		// Bots get device "bot" from Enricher.Row (via ClassifyBot), not here.
		{"googlebot", uaGoogleBot, UA{DeviceUnknown, "Other", "Googlebot"}},
		{"unknown", "SomethingNew/1.0", UA{DeviceUnknown, "Other", "Other"}},
		{"empty", "", UA{DeviceUnknown, "Other", "Other"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseUA(tt.ua); got != tt.want {
				t.Errorf("got  %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestEnricherMarksBotDevice(t *testing.T) {
	r := Enricher{}.Row(event.Click{EventID: "z", ReceivedAt: time.Now(), Method: "GET", UserAgent: uaGoogleBot})
	if r.IsBot != 1 || r.BotReason != BotUA || r.DeviceType != DeviceBot || r.Browser != "Googlebot" {
		t.Errorf("bot row: is_bot=%d reason=%q device=%q browser=%q", r.IsBot, r.BotReason, r.DeviceType, r.Browser)
	}
}

func TestClassifyBot(t *testing.T) {
	tests := []struct {
		name   string
		method string
		ua     string
		secs   int64
		want   string
	}{
		{"human iphone", "GET", uaIPhoneSafari, 3600, BotNone},
		{"human, legacy link (no time)", "GET", uaWinEdge, -1, BotNone},
		{"head", "HEAD", uaIPhoneSafari, 3600, BotHead},
		{"empty ua", "GET", "  ", 3600, BotEmptyUA},
		{"googlebot", "GET", uaGoogleBot, 3600, BotUA},
		{"curl", "GET", uaCurl, 3600, BotUA},
		{"headless chrome", "GET", uaHeadless, 3600, BotUA},
		{"mimecast", "GET", uaMimecast, 3600, BotScanner},
		{"whatsapp preview", "GET", uaWhatsApp, 3600, BotLinkPreview},
		{"too fast", "GET", uaIPhoneSafari, 2, BotTooFast},
		{"just slow enough", "GET", uaIPhoneSafari, TooFastSeconds, BotNone},
		{"head beats ua", "HEAD", uaCurl, 3600, BotHead},
		// From the crawler-user-agents library:
		{"python requests", "GET", "python-requests/2.32.3", 3600, BotUA},
		{"go http client", "GET", "Go-http-client/1.1", 3600, BotUA},
		{"bingbot", "GET", "Mozilla/5.0 (compatible; bingbot/2.0; +http://www.bing.com/bingbot.htm)", 3600, BotUA},
		// Domain lists take precedence to keep categories meaningful:
		{"barracuda", "GET", "Mozilla/5.0 (compatible; Barracuda Sentinel (EE))", 3600, BotScanner},
		{"slack unfurl", "GET", "Slackbot-LinkExpanding 1.0 (+https://api.slack.com/robots)", 3600, BotLinkPreview},
		{"facebook", "GET", "facebookexternalhit/1.1 (+http://www.facebook.com/externalhit_uatext.php)", 3600, BotLinkPreview},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ClassifyBot(tt.method, tt.ua, tt.secs); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

type fakeGeo struct{ got netip.Addr }

func (g *fakeGeo) Country(a netip.Addr) string { g.got = a; return "UA" }

func TestEnricherRow(t *testing.T) {
	gen := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	ev := event.Click{
		Schema: 1, EventID: "0193a6f2-6c1e-7b3a-9c41-2f6d8e0a1b2c",
		ReceivedAt: gen.Add(90 * time.Minute), ContractVersion: 1,
		AccountID: 1042, ContactID: 7, MessageID: 9, Channel: "email",
		LinkGeneratedAt: &gen, TargetURL: "https://Some-Business.com/my-awesome-product?x=1",
		Method: "GET", IP: "203.0.113.57", UserAgent: uaIPhoneSafari,
		Referer: "https://mail.google.com/", AcceptLanguage: "uk-UA,uk;q=0.9,en;q=0.8",
	}
	geo := &fakeGeo{}
	r := Enricher{Geo: geo}.Row(ev)

	if geo.got.String() != "203.0.113.57" {
		t.Errorf("geo must see the full IP, got %s", geo.got)
	}
	if r.IPTrunc.String() != "203.0.113.0" {
		t.Errorf("stored IP not truncated: %s", r.IPTrunc)
	}
	if r.SecondsToClick == nil || *r.SecondsToClick != 5400 {
		t.Errorf("seconds_to_click = %v", r.SecondsToClick)
	}
	checks := map[string][2]string{
		"host":     {r.TargetHost, "some-business.com"},
		"path":     {r.TargetPath, "/my-awesome-product"},
		"country":  {r.Country, "UA"},
		"device":   {r.DeviceType, DeviceMobile},
		"os":       {r.OS, "iOS"},
		"browser":  {r.Browser, "Mobile Safari"},
		"language": {r.AcceptLanguage, "uk-UA"},
		"bot":      {r.BotReason, BotNone},
	}
	for name, c := range checks {
		if c[0] != c[1] {
			t.Errorf("%s = %q, want %q", name, c[0], c[1])
		}
	}
	if r.IsBot != 0 || r.ContractVersion != 1 {
		t.Errorf("is_bot=%d contract=%d", r.IsBot, r.ContractVersion)
	}
}

func TestEnricherBotAndEdgeCases(t *testing.T) {
	gen := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	ev := event.Click{
		EventID: "x", ReceivedAt: gen.Add(-3 * time.Second), // clock skew
		LinkGeneratedAt: &gen, TargetURL: "https://example.com", Method: "GET",
		UserAgent: uaIPhoneSafari, IP: "not-an-ip",
	}
	r := Enricher{}.Row(ev)
	if r.SecondsToClick == nil || *r.SecondsToClick != 0 {
		t.Errorf("negative skew not clamped: %v", r.SecondsToClick)
	}
	if r.BotReason != BotTooFast || r.IsBot != 1 || r.DeviceType != DeviceBot {
		t.Errorf("bot fields: reason=%q is_bot=%d device=%q", r.BotReason, r.IsBot, r.DeviceType)
	}
	if r.IPTrunc.IsValid() || r.Country != "" {
		t.Errorf("bad IP produced %s / %q", r.IPTrunc, r.Country)
	}
	if r.TargetPath != "/" {
		t.Errorf("empty path = %q, want /", r.TargetPath)
	}

	legacy := Enricher{}.Row(event.Click{EventID: "y", ReceivedAt: gen, Method: "GET", UserAgent: uaWinEdge, IP: "::ffff:198.51.100.7"})
	if legacy.SecondsToClick != nil || legacy.LinkGeneratedAt != nil || legacy.BotReason != BotNone {
		t.Errorf("legacy row: %+v", legacy)
	}
	if legacy.IPTrunc.String() != "198.51.100.0" {
		t.Errorf("mapped IP: %s", legacy.IPTrunc)
	}
}

// Real browsers, including in-app mail clients, must never be flagged.
func TestNoFalsePositivesOnBrowsers(t *testing.T) {
	for _, ua := range []string{
		uaIPhoneSafari, uaIPhoneGmail, uaAndroidChrome, uaAndroidTablet, uaIPad,
		uaWinEdge, uaMacFirefox, uaMacSafari, uaLinuxChrome, uaSamsung,
		"Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 [FBAN/FBIOS;FBAV/490.0]",
		"Mozilla/5.0 (Linux; Android 14; SM-S918B) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36 Instagram 350.0",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) GSA/340.0 Mobile/15E148 Safari/604.1",
	} {
		if r := ClassifyBot("GET", ua, 3600); r != BotNone {
			t.Errorf("human UA flagged as %q: %.80s", r, ua)
		}
	}
}

func BenchmarkClassifyBot(b *testing.B) {
	uas := []string{uaIPhoneSafari, uaWinEdge, uaGoogleBot, uaCurl, uaMimecast}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		ClassifyBot("GET", uas[i%len(uas)], 3600)
		i++
	}
}

// BenchmarkParseUA measures the steady state: click traffic repeats the same
// User-Agents, so lookups are served from the parser's cache.
func BenchmarkParseUA(b *testing.B) {
	uas := []string{uaIPhoneSafari, uaIPhoneGmail, uaAndroidChrome, uaWinEdge, uaMacSafari}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		ParseUA(uas[i%len(uas)])
		i++
	}
}

func TestPrimaryLanguage(t *testing.T) {
	for in, want := range map[string]string{
		"en-US,en;q=0.9": "en-US", "de": "de", "": "", "*": "", "fr;q=0.8": "fr",
	} {
		if got := primaryLanguage(in); got != want {
			t.Errorf("primaryLanguage(%q) = %q, want %q", in, got, want)
		}
	}
}
