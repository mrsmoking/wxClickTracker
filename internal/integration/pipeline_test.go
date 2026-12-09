//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/mrsmoking/wxClickTracker/internal/amqpx"
	"github.com/mrsmoking/wxClickTracker/internal/clientip"
	"github.com/mrsmoking/wxClickTracker/internal/enrich"
	"github.com/mrsmoking/wxClickTracker/internal/event"
	"github.com/mrsmoking/wxClickTracker/internal/ingest"
	"github.com/mrsmoking/wxClickTracker/internal/link"
	"github.com/mrsmoking/wxClickTracker/internal/publisher"
	"github.com/mrsmoking/wxClickTracker/internal/spool"
	"github.com/mrsmoking/wxClickTracker/internal/store"
	"github.com/mrsmoking/wxClickTracker/internal/tracker"
)

var testKey = []byte("integration-test-key-0123456789ab")

const iphoneUA = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1"

// stack is one isolated pipeline: its own exchange/queue, its own goroutines.
type stack struct {
	topo   amqpx.Topology
	pub    *publisher.Publisher
	cons   *ingest.Consumer
	server *httptest.Server
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newStack(t *testing.T) *stack {
	t.Helper()
	name := "it-" + strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-"))
	s := &stack{topo: amqpx.Topology{Exchange: name, Queue: name}}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel

	sp, err := spool.Open(t.TempDir(), 64<<20, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	s.pub = publisher.New(publisher.Config{BatchSize: 50}, func(context.Context) (publisher.Sink, error) {
		sink, err := amqpx.DialSink(amqpURL, "it-tracker", s.topo)
		if err != nil {
			return nil, err
		}
		return sink, nil
	}, sp, quiet)

	w, err := store.Open(ctx, chDSN)
	if err != nil {
		t.Fatal(err)
	}
	s.cons = ingest.New(ingest.Config{BatchSize: 100, FlushInterval: 200 * time.Millisecond},
		func(context.Context) (<-chan amqp.Delivery, io.Closer, error) {
			d, conn, err := amqpx.Consume(amqpURL, "it-ingester", s.topo, 100)
			if err != nil {
				return nil, nil, err
			}
			return d, conn, nil
		}, w, enrich.Enricher{Geo: enrich.NoGeo{}}, quiet, nil)

	s.wg.Add(2)
	go func() { defer s.wg.Done(); _ = s.pub.Run(ctx) }()
	go func() { defer s.wg.Done(); _ = s.cons.Run(ctx) }()

	s.server = httptest.NewServer(tracker.NewMux(&tracker.ClickHandler{
		Verifier: link.NewVerifier(map[string][]byte{"k1": testKey}, false),
		IPs:      clientip.New([]netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}),
		Emitter:  s.pub,
		Log:      quiet,
	}))

	t.Cleanup(func() {
		s.server.Close()
		cancel()
		s.wg.Wait()
		_ = w.Close()
	})
	eventually(t, 30*time.Second, "publisher connected", s.pub.Connected)
	return s
}

var noFollow = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Timeout:       5 * time.Second,
}

// click returns the status code and Location header.
func (s *stack) click(t *testing.T, method, query, ua, xff string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, s.server.URL+"/click?"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("X-Forwarded-For", xff)
	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode, resp.Header.Get("Location")
}

func signed(t *testing.T, account uint64, target string, generatedAt time.Time) string {
	t.Helper()
	q, err := link.Sign("k1", testKey, link.Params{
		AccountID: account, ContactID: 7, MessageID: 9, Channel: link.ChannelEmail,
		GeneratedAt: generatedAt, Target: target,
	})
	if err != nil {
		t.Fatal(err)
	}
	return q
}

// The whole pipeline: real HTTP, real RabbitMQ, real ClickHouse, production schema.
func TestClickToClickHouse(t *testing.T) {
	s := newStack(t)
	const account = 100001
	target := "https://Some-Business.com/my-awesome-product?utm_source=mail"
	q := signed(t, account, target, time.Now().Add(-10*time.Minute))

	for range 50 {
		if code, loc := s.click(t, "GET", q, iphoneUA, "203.0.113.57"); code != http.StatusFound || loc != target {
			t.Fatalf("GET: %d %q", code, loc)
		}
	}
	for range 5 {
		if code, _ := s.click(t, "HEAD", q, iphoneUA, "203.0.113.57"); code != http.StatusFound {
			t.Fatalf("HEAD: %d", code)
		}
	}
	tampered := strings.Replace(q, "a=100001", "a=100002", 1)
	if code, _ := s.click(t, "GET", tampered, iphoneUA, "203.0.113.57"); code != http.StatusBadRequest {
		t.Fatalf("tampered link: %d", code)
	}

	eventually(t, 30*time.Second, "55 rows in ClickHouse", func() bool {
		return queryUint(t, "SELECT count() FROM clicks FINAL WHERE account_id = ?", account) == 55
	})
	if n := queryUint(t, "SELECT count() FROM clicks WHERE account_id = 100002"); n != 0 {
		t.Fatalf("tampered click stored: %d rows", n)
	}

	// Enrichment as stored.
	var (
		ip, host, path, device, browser, reason string
		secs                                    *uint32
		bots                                    uint64
	)
	row := chConn.QueryRow(context.Background(), `
		SELECT toString(ip_trunc), target_host, target_path, device_type, browser, seconds_to_click
		FROM clicks WHERE account_id = ? AND method = 'GET' LIMIT 1`, account)
	if err := row.Scan(&ip, &host, &path, &device, &browser, &secs); err != nil {
		t.Fatal(err)
	}
	if ip != "::ffff:203.0.113.0" || host != "some-business.com" || path != "/my-awesome-product" ||
		device != "mobile" || browser != "Mobile Safari" {
		t.Fatalf("row: ip=%s host=%s path=%s device=%s browser=%s", ip, host, path, device, browser)
	}
	if secs == nil || *secs < 590 || *secs > 700 {
		t.Fatalf("seconds_to_click = %v, want ~600 (ALIAS column)", secs)
	}
	if err := chConn.QueryRow(context.Background(),
		"SELECT count(), any(bot_reason) FROM clicks WHERE account_id = ? AND is_bot = 1", account).Scan(&bots, &reason); err != nil {
		t.Fatal(err)
	}
	if bots != 5 || reason != enrich.BotHead {
		t.Fatalf("bots=%d reason=%q, want 5 head", bots, reason)
	}

	// Materialized view feeds the dashboard aggregate.
	if n := queryUint(t, `SELECT countMerge(clicks) FROM clicks_daily WHERE account_id = ? AND is_bot = 0`, account); n != 50 {
		t.Fatalf("clicks_daily human clicks = %d, want 50", n)
	}
}

// At-least-once delivery may insert an event more than once; storage must
// collapse it. Two cases:
//   - duplicates in one batch: collapsed on insert (optimize_on_insert);
//   - duplicates in different batches: separate parts until a merge, so reads
//     must use FINAL or uniqExact(event_id).
func TestRedeliveryIsDeduplicated(t *testing.T) {
	s := newStack(t)
	sink, err := amqpx.DialSink(amqpURL, "it-dup", s.topo)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sink.Close() }()

	newMsg := func(account uint64) amqpx.Message {
		ev := event.Click{
			Schema: 1, EventID: uuid.Must(uuid.NewV7()).String(), ReceivedAt: time.Now().UTC(),
			ContractVersion: 1, AccountID: account, ContactID: 1, MessageID: 1, Channel: "email",
			TargetURL: "https://example.com/", Method: "GET", IP: "198.51.100.1", UserAgent: iphoneUA,
		}
		body, _ := json.Marshal(ev)
		return amqpx.Message{ID: ev.EventID, Timestamp: ev.ReceivedAt, Body: body}
	}
	publish := func(msgs ...amqpx.Message) {
		t.Helper()
		if err := sink.Publish(context.Background(), msgs); err != nil {
			t.Fatal(err)
		}
	}
	insertedAfter := func(n uint64) func() bool {
		return func() bool { return s.cons.Stats.Inserted.Load() >= n }
	}

	t.Run("same batch", func(t *testing.T) {
		const account = 100010
		m := newMsg(account)
		publish(m, m, m)
		eventually(t, 30*time.Second, "3 deliveries inserted", insertedAfter(3))
		if n := queryUint(t, "SELECT count() FROM clicks WHERE account_id = ?", account); n != 1 {
			t.Fatalf("raw count = %d, want 1 (collapsed on insert)", n)
		}
	})

	t.Run("separate batches", func(t *testing.T) {
		const account = 100011
		m := newMsg(account)
		base := s.cons.Stats.Inserted.Load()
		for i := range uint64(3) {
			publish(m)
			eventually(t, 30*time.Second, "delivery inserted", insertedAfter(base+i+1))
		}
		raw := queryUint(t, "SELECT count() FROM clicks WHERE account_id = ?", account)
		if raw < 1 || raw > 3 {
			t.Fatalf("raw count = %d", raw)
		}
		t.Logf("raw rows before merge: %d", raw)
		if n := queryUint(t, "SELECT count() FROM clicks FINAL WHERE account_id = ?", account); n != 1 {
			t.Fatalf("FINAL count = %d, want 1", n)
		}
		if n := queryUint(t, "SELECT uniqExact(event_id) FROM clicks WHERE account_id = ?", account); n != 1 {
			t.Fatalf("uniqExact(event_id) = %d, want 1", n)
		}
		if err := chConn.Exec(context.Background(), "OPTIMIZE TABLE clicks FINAL"); err != nil {
			t.Fatal(err)
		}
		if n := queryUint(t, "SELECT count() FROM clicks WHERE account_id = ?", account); n != 1 {
			t.Fatalf("after merge raw count = %d, want 1", n)
		}
	})
}

// A message the ingester cannot decode must go to the DLQ, not block the queue.
func TestPoisonMessageGoesToDLQ(t *testing.T) {
	s := newStack(t)
	const account = 100020
	sink, err := amqpx.DialSink(amqpURL, "it-poison", s.topo)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sink.Close() }()

	good := event.Click{
		Schema: 1, EventID: uuid.Must(uuid.NewV7()).String(), ReceivedAt: time.Now().UTC(),
		AccountID: account, TargetURL: "https://example.com/", Method: "GET", UserAgent: iphoneUA,
	}
	goodBody, _ := json.Marshal(good)
	if err := sink.Publish(context.Background(), []amqpx.Message{
		{ID: "poison-1", Timestamp: time.Now(), Body: []byte("{not json")},
		{ID: good.EventID, Timestamp: time.Now(), Body: goodBody},
	}); err != nil {
		t.Fatal(err)
	}

	eventually(t, 30*time.Second, "good message stored behind the poison one", func() bool {
		return queryUint(t, "SELECT count() FROM clicks WHERE account_id = ?", account) == 1
	})
	eventually(t, 30*time.Second, "poison message in DLQ", func() bool {
		return dlqDepth(t, s.topo.Queue+".dlq") == 1
	})
	if s.cons.Stats.Poison.Load() != 1 {
		t.Fatalf("poison stat = %d", s.cons.Stats.Poison.Load())
	}
}

func dlqDepth(t *testing.T, queue string) int {
	t.Helper()
	conn, err := amqpx.Dial(amqpURL, "it-inspect")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	q, err := ch.QueueDeclarePassive(queue, true, false, false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	return q.Messages
}
