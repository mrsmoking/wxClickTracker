package tracker

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mrsmoking/wxClickTracker/internal/clientip"
	"github.com/mrsmoking/wxClickTracker/internal/event"
	"github.com/mrsmoking/wxClickTracker/internal/link"
)

var (
	testKey  = []byte("0123456789abcdef0123456789abcdef")
	fixedNow = time.Date(2026, 12, 7, 10, 0, 12, 345e6, time.UTC)
	genAt    = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	target   = "https://some-business.com/my-awesome-product?utm_source=mail"
)

type recorder struct {
	mu     sync.Mutex
	events []event.Click
}

func (r *recorder) Emit(e event.Click) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

type fixture struct {
	mux      http.Handler
	emitted  *recorder
	outcomes []Outcome
}

func newFixture(t *testing.T, legacy bool) *fixture {
	t.Helper()
	f := &fixture{emitted: &recorder{}}
	h := &ClickHandler{
		Verifier: link.NewVerifier(map[string][]byte{"k1": testKey}, legacy),
		IPs:      clientip.New([]netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}),
		Emitter:  f.emitted,
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:      func() time.Time { return fixedNow },
		NewID:    func() string { return "0193a6f2-6c1e-7b3a-9c41-2f6d8e0a1b2c" },
		Observe:  func(o Outcome) { f.outcomes = append(f.outcomes, o) },
	}
	f.mux = NewMux(h)
	return f
}

func signedQuery(t *testing.T) string {
	t.Helper()
	q, err := link.Sign("k1", testKey, link.Params{
		AccountID: 1042, ContactID: 99812331, MessageID: 5510023,
		Channel: link.ChannelEmail, GeneratedAt: genAt, Target: target,
	})
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func (f *fixture) do(method, url string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(context.Background(), method, url, nil)
	req.RemoteAddr = "10.0.0.2:5555" // HAProxy
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	return rec
}

func TestValidClickRedirectsAndEmits(t *testing.T) {
	f := newFixture(t, false)
	rec := f.do("GET", "/click?"+signedQuery(t), map[string]string{
		"X-Forwarded-For": "198.51.100.7",
		"User-Agent":      "Mozilla/5.0 (iPhone)",
		"Referer":         "https://mail.example.com/",
		"Accept-Language": "en-US,en;q=0.9",
	})

	if rec.Code != http.StatusFound {
		t.Fatalf("status %d, want 302", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != target {
		t.Fatalf("Location %q, want %q", got, target)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("Cache-Control %q must forbid caching (repeat clicks must reach us)", cc)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("unexpected body %q", rec.Body.String())
	}

	if len(f.emitted.events) != 1 {
		t.Fatalf("emitted %d events, want 1", len(f.emitted.events))
	}
	ev := f.emitted.events[0]
	want := event.Click{
		Schema: 1, EventID: "0193a6f2-6c1e-7b3a-9c41-2f6d8e0a1b2c", ReceivedAt: fixedNow,
		ContractVersion: 1, AccountID: 1042, ContactID: 99812331, MessageID: 5510023,
		Channel: "email", TargetURL: target, Method: "GET", IP: "198.51.100.7",
		UserAgent: "Mozilla/5.0 (iPhone)", Referer: "https://mail.example.com/", AcceptLanguage: "en-US,en;q=0.9",
	}
	if ev.LinkGeneratedAt == nil || !ev.LinkGeneratedAt.Equal(genAt) {
		t.Fatalf("LinkGeneratedAt = %v", ev.LinkGeneratedAt)
	}
	ev.LinkGeneratedAt = nil
	if ev != want {
		t.Fatalf("event\n got  %+v\n want %+v", ev, want)
	}
	if f.outcomes[0] != OutcomeRedirect {
		t.Fatalf("outcome %v", f.outcomes)
	}
}

func TestHeadRedirectsAndRecordsMethod(t *testing.T) {
	// Mail scanners issue HEAD; they must get the redirect (or the mail is
	// flagged), and the ingester marks the event as a bot by method.
	f := newFixture(t, false)
	rec := f.do("HEAD", "/click?"+signedQuery(t), nil)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != target {
		t.Fatalf("HEAD: status %d location %q", rec.Code, rec.Header().Get("Location"))
	}
	if len(f.emitted.events) != 1 || f.emitted.events[0].Method != "HEAD" {
		t.Fatalf("events %+v", f.emitted.events)
	}
}

func TestRejectedLinksNeverRedirect(t *testing.T) {
	q := signedQuery(t)
	evil := link.EncodeTarget("https://evil.example/")
	tampered := strings.Replace(q, "&u=", "&u="+evil+"&x=", 1)

	tests := []struct {
		name    string
		url     string
		outcome Outcome
	}{
		{"tampered target", "/click?" + tampered, OutcomeBadSignature},
		{"no params", "/click", OutcomeMalformed},
		{"unknown key", "/click?" + strings.Replace(q, "k=k1", "k=k7", 1), OutcomeUnknownKey},
		{"future version", "/click?" + strings.Replace(q, "v=1", "v=9", 1), OutcomeBadVersion},
		{"legacy while disabled", "/click?account=1&contact=2&link=aHR0cHM6Ly9ldmlsLmV4YW1wbGU", OutcomeLegacyOff},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, false)
			rec := f.do("GET", tt.url, nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400", rec.Code)
			}
			if loc := rec.Header().Get("Location"); loc != "" {
				t.Fatalf("rejected link redirected to %q", loc)
			}
			if len(f.emitted.events) != 0 {
				t.Fatal("rejected link emitted an event")
			}
			if len(f.outcomes) != 1 || f.outcomes[0] != tt.outcome {
				t.Fatalf("outcomes %v, want %v", f.outcomes, tt.outcome)
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
				t.Fatalf("content-type %q", ct)
			}
			if strings.Contains(rec.Body.String(), "evil") {
				t.Fatal("error page reflects request data")
			}
		})
	}
}

func TestLegacyEnabled(t *testing.T) {
	f := newFixture(t, true)
	rec := f.do("GET", "/click?account=7&contact=8&link="+link.EncodeTarget(target), nil)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != target {
		t.Fatalf("status %d location %q", rec.Code, rec.Header().Get("Location"))
	}
	ev := f.emitted.events[0]
	if ev.ContractVersion != 0 || ev.AccountID != 7 || ev.Channel != "" || ev.LinkGeneratedAt != nil {
		t.Fatalf("legacy event %+v", ev)
	}
	if f.outcomes[0] != OutcomeLegacy {
		t.Fatalf("outcome %v", f.outcomes)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	f := newFixture(t, false)
	rec := f.do("POST", "/click?"+signedQuery(t), nil)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("status %d allow %q", rec.Code, rec.Header().Get("Allow"))
	}
	if len(f.emitted.events) != 0 {
		t.Fatal("POST emitted an event")
	}
}

func TestHeaderClipping(t *testing.T) {
	f := newFixture(t, false)
	f.do("GET", "/click?"+signedQuery(t), map[string]string{
		"User-Agent": strings.Repeat("я", 400), // 800 bytes of 2-byte runes
	})
	ua := f.emitted.events[0].UserAgent
	if len(ua) > event.MaxUserAgent {
		t.Fatalf("UA not clipped: %d bytes", len(ua))
	}
	if !strings.HasPrefix(strings.Repeat("я", 400), ua) || len(ua)%2 != 0 {
		t.Fatal("UA clipped mid-rune")
	}
}

func TestDirectClientCannotSpoofIP(t *testing.T) {
	f := newFixture(t, false)
	req := httptest.NewRequestWithContext(context.Background(), "GET", "/click?"+signedQuery(t), nil)
	req.RemoteAddr = "203.0.113.9:1234" // not a trusted proxy
	req.Header.Set("X-Forwarded-For", "1.1.1.1")
	f.mux.ServeHTTP(httptest.NewRecorder(), req)
	if ip := f.emitted.events[0].IP; ip != "203.0.113.9" {
		t.Fatalf("ip %q", ip)
	}
}

func TestMuxExtras(t *testing.T) {
	f := newFixture(t, false)
	if rec := f.do("GET", "/robots.txt", nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), "Disallow: /") {
		t.Fatalf("robots: %d %q", rec.Code, rec.Body.String())
	}
	if rec := f.do("GET", "/anything", nil); rec.Code != 404 {
		t.Fatalf("unknown path: %d", rec.Code)
	}
	if rec := f.do("HEAD", "/nope", nil); rec.Body.Len() != 0 {
		t.Fatal("HEAD error page has a body")
	}
}

func BenchmarkClick(b *testing.B) {
	q, _ := link.Sign("k1", testKey, link.Params{
		AccountID: 1042, ContactID: 99812331, MessageID: 5510023,
		Channel: link.ChannelEmail, GeneratedAt: genAt, Target: target,
	})
	h := NewMux(&ClickHandler{
		Verifier: link.NewVerifier(map[string][]byte{"k1": testKey}, false),
		IPs:      clientip.New([]netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}),
		Emitter:  discard{},
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	req := httptest.NewRequestWithContext(context.Background(), "GET", "/click?"+q, nil)
	req.RemoteAddr = "10.0.0.2:5555"
	req.Header.Set("X-Forwarded-For", "198.51.100.7")
	req.Header.Set("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X)")
	b.ReportAllocs()
	for b.Loop() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			b.Fatal(rec.Code)
		}
	}
}

type discard struct{}

func (discard) Emit(event.Click) {}
