package metrics

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mrsmoking/wxClickTracker/internal/enrich"
	"github.com/mrsmoking/wxClickTracker/internal/event"
	"github.com/mrsmoking/wxClickTracker/internal/ingest"
	"github.com/mrsmoking/wxClickTracker/internal/publisher"
	"github.com/mrsmoking/wxClickTracker/internal/spool"
	"github.com/mrsmoking/wxClickTracker/internal/tracker"
)

func scrape(t *testing.T, h http.Handler) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), "GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("scrape status %d", rec.Code)
	}
	return rec.Body.String()
}

func mustContain(t *testing.T, body string, lines ...string) {
	t.Helper()
	for _, l := range lines {
		if !strings.Contains(body, l+"\n") {
			t.Errorf("metrics output lacks %q", l)
		}
	}
}

func TestTrackerMetrics(t *testing.T) {
	sp, err := spool.Open(t.TempDir(), 1<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	pub := publisher.New(publisher.Config{BufferSize: 10}, func(context.Context) (publisher.Sink, error) {
		return nil, errors.New("down")
	}, sp, quiet)
	for range 15 { // 10 buffered, 5 overflow to spool
		pub.Emit(event.Click{EventID: "x"})
	}

	reg := NewRegistry("tracker", "1.2.3")
	m := NewTracker(reg, pub)
	m.Observe(tracker.OutcomeRedirect)
	m.Observe(tracker.OutcomeRedirect)
	m.Observe(tracker.OutcomeBadSignature)
	h := m.Instrument(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(302) }))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(context.Background(), "GET", "/click", nil))

	body := scrape(t, Handler(reg))
	mustContain(t, body,
		`build_info{service="tracker",version="1.2.3"} 1`,
		`tracker_requests_total{outcome="redirect"} 2`,
		`tracker_requests_total{outcome="bad_signature"} 1`,
		`tracker_requests_total{outcome="legacy_redirect"} 0`, // pre-created series
		`tracker_request_duration_seconds_count 1`,
		`tracker_buffer_events 10`,
		`tracker_events_overflow_total 5`,
		`tracker_events_spooled_total 5`,
		`tracker_events_dropped_total 0`,
		`tracker_broker_connected 0`,
	)
	if !strings.Contains(body, "go_goroutines") || !strings.Contains(body, "process_") {
		t.Error("runtime/process collectors missing")
	}
}

func TestIngesterMetrics(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := ingest.New(ingest.Config{}, nil, nil, enrich.Enricher{}, quiet, nil)
	c.Stats.Inserted.Add(42)
	c.Stats.Poison.Add(1)
	c.Stats.LastInsert.Store(1_800_000_000)

	reg := NewRegistry("ingester", "dev")
	hooks := NewIngester(reg, c, func() bool { return true })
	hooks.BatchWritten(42, 30*time.Millisecond)
	hooks.Bot(enrich.BotScanner)
	hooks.Bot(enrich.BotScanner)

	body := scrape(t, Handler(reg))
	mustContain(t, body,
		`ingester_rows_inserted_total 42`,
		`ingester_poison_messages_total 1`,
		`ingester_last_insert_timestamp_seconds 1.8e+09`,
		`ingester_consuming 1`,
		`ingester_batch_rows_sum 42`,
		`ingester_insert_duration_seconds_count 1`,
		`ingester_bot_clicks_total{reason="ua_scanner"} 2`,
		`ingester_bot_clicks_total{reason="head"} 0`,
	)
}
