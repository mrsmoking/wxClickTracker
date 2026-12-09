package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/mrsmoking/wxClickTracker/internal/amqpx"
	"github.com/mrsmoking/wxClickTracker/internal/enrich"
	"github.com/mrsmoking/wxClickTracker/internal/event"
)

// acker records what the consumer did with each delivery tag.
type acker struct {
	mu     sync.Mutex
	acks   []uint64 // multiple-acks, by tag
	nacked map[uint64]bool
}

func newAcker() *acker { return &acker{nacked: map[uint64]bool{}} }

func (a *acker) Ack(tag uint64, multiple bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !multiple {
		return errors.New("test expects multiple acks")
	}
	a.acks = append(a.acks, tag)
	return nil
}

func (a *acker) Nack(tag uint64, multiple, requeue bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if multiple || requeue {
		return errors.New("poison must be nacked singly without requeue")
	}
	a.nacked[tag] = true
	return nil
}

func (a *acker) Reject(uint64, bool) error { return errors.New("unexpected reject") }

func (a *acker) ackedUpTo() uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.acks) == 0 {
		return 0
	}
	return a.acks[len(a.acks)-1]
}

func (a *acker) isNacked(tag uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.nacked[tag]
}

// writer is a fake ClickHouse.
type writer struct {
	mu       sync.Mutex
	failNext int  // fail this many writes
	down     bool // fail every write
	rows     []enrich.Row
	batches  []int
}

func (w *writer) Write(_ context.Context, rows []enrich.Row) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.down {
		return errors.New("connection refused")
	}
	if w.failNext > 0 {
		w.failNext--
		return errors.New("too many parts")
	}
	w.rows = append(w.rows, rows...)
	w.batches = append(w.batches, len(rows))
	return nil
}

func (w *writer) snapshot() (rows []enrich.Row, batches []int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]enrich.Row(nil), w.rows...), append([]int(nil), w.batches...)
}

func (w *writer) setDown(v bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.down = v
}

// conn is one fake AMQP connection.
type conn struct {
	ch     chan amqp.Delivery
	ack    *acker
	tag    uint64
	once   sync.Once
	closed chan struct{}
}

func (c *conn) Close() error { c.once.Do(func() { close(c.closed) }); return nil }

func (c *conn) deliver(body []byte, typ string) uint64 {
	c.tag++
	c.ch <- amqp.Delivery{Acknowledger: c.ack, DeliveryTag: c.tag, Body: body, Type: typ, MessageId: fmt.Sprint(c.tag)}
	return c.tag
}

type broker struct {
	mu    sync.Mutex
	conns []*conn
	ready chan *conn
}

func newBroker() *broker { return &broker{ready: make(chan *conn, 10)} }

func (b *broker) dial(context.Context) (<-chan amqp.Delivery, io.Closer, error) {
	c := &conn{ch: make(chan amqp.Delivery, 100), ack: newAcker(), closed: make(chan struct{})}
	b.mu.Lock()
	b.conns = append(b.conns, c)
	b.mu.Unlock()
	b.ready <- c
	return c.ch, c, nil
}

func (b *broker) next(t *testing.T) *conn {
	t.Helper()
	select {
	case c := <-b.ready:
		return c
	case <-time.After(3 * time.Second):
		t.Fatal("consumer did not connect")
		return nil
	}
}

func body(t *testing.T, id string) []byte {
	t.Helper()
	b, err := json.Marshal(event.Click{
		Schema: 1, EventID: id, ReceivedAt: time.Now().UTC(), AccountID: 1, Method: "GET",
		UserAgent: "Mozilla/5.0 (iPhone)", TargetURL: "https://example.com/", IP: "203.0.113.5",
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func uuidN(i int) string { return fmt.Sprintf("0193a6f2-6c1e-7b3a-9c41-%012d", i) }

type harness struct {
	b      *broker
	w      *writer
	c      *Consumer
	cancel context.CancelFunc
	done   chan error
}

func start(t *testing.T, cfg Config) *harness {
	t.Helper()
	cfg.BackoffMin, cfg.BackoffMax = 2*time.Millisecond, 10*time.Millisecond
	h := &harness{b: newBroker(), w: &writer{}, done: make(chan error, 1)}
	h.c = New(cfg, h.b.dial, h.w, enrich.Enricher{}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() { h.done <- h.c.Run(ctx) }()
	t.Cleanup(func() { h.stop(t) })
	return h
}

func (h *harness) stop(t *testing.T) {
	if h.cancel == nil {
		return
	}
	h.cancel()
	h.cancel = nil
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func TestBatchesBySizeAndTime(t *testing.T) {
	h := start(t, Config{BatchSize: 5, FlushInterval: 50 * time.Millisecond})
	c := h.b.next(t)
	for i := range 12 {
		c.deliver(body(t, uuidN(i)), amqpx.MessageType)
	}
	eventually(t, "all 12 acked", func() bool { return c.ack.ackedUpTo() == 12 })
	rows, batches := h.w.snapshot()
	if len(rows) != 12 || fmt.Sprint(batches) != "[5 5 2]" {
		t.Fatalf("rows=%d batches=%v, want 12 rows in [5 5 2]", len(rows), batches)
	}
	if got := h.c.Stats.Inserted.Load(); got != 12 {
		t.Fatalf("inserted stat %d", got)
	}
}

func TestAckOnlyAfterSuccessfulInsert(t *testing.T) {
	h := start(t, Config{BatchSize: 3, FlushInterval: time.Hour})
	h.w.setDown(true)
	c := h.b.next(t)
	for i := range 3 {
		c.deliver(body(t, uuidN(i)), amqpx.MessageType)
	}
	eventually(t, "insert retried", func() bool { return h.c.Stats.InsertErrors.Load() >= 3 })
	if c.ack.ackedUpTo() != 0 {
		t.Fatal("acked while ClickHouse was down: data loss on crash")
	}
	h.w.setDown(false)
	eventually(t, "acked after recovery", func() bool { return c.ack.ackedUpTo() == 3 })
	if rows, _ := h.w.snapshot(); len(rows) != 3 {
		t.Fatalf("rows %d", len(rows))
	}
}

func TestPoisonGoesToDLQAndDoesNotBlockBatch(t *testing.T) {
	h := start(t, Config{BatchSize: 3, FlushInterval: time.Hour})
	c := h.b.next(t)
	good1 := c.deliver(body(t, uuidN(1)), amqpx.MessageType)
	badJSON := c.deliver([]byte("{not json"), amqpx.MessageType)
	badID := c.deliver(body(t, "not-a-uuid"), amqpx.MessageType)
	badType := c.deliver(body(t, uuidN(9)), "order.v1")
	_ = good1
	c.deliver(body(t, uuidN(2)), "") // empty type tolerated (manual publish)
	last := c.deliver(body(t, uuidN(3)), amqpx.MessageType)

	eventually(t, "good batch acked", func() bool { return c.ack.ackedUpTo() == last })
	for _, tag := range []uint64{badJSON, badID, badType} {
		if !c.ack.isNacked(tag) {
			t.Errorf("poison tag %d not nacked", tag)
		}
	}
	if rows, _ := h.w.snapshot(); len(rows) != 3 {
		t.Fatalf("rows %d, want 3 good ones", len(rows))
	}
	if h.c.Stats.Poison.Load() != 3 {
		t.Fatalf("poison stat %d", h.c.Stats.Poison.Load())
	}
}

func TestShutdownFlushesPartialBatch(t *testing.T) {
	h := start(t, Config{BatchSize: 1000, FlushInterval: time.Hour})
	c := h.b.next(t)
	for i := range 7 {
		c.deliver(body(t, uuidN(i)), amqpx.MessageType)
	}
	eventually(t, "messages received", func() bool { return len(c.ch) == 0 })
	time.Sleep(10 * time.Millisecond) // let the loop append the last one
	h.stop(t)
	if rows, _ := h.w.snapshot(); len(rows) != 7 {
		t.Fatalf("rows %d, want 7 flushed on shutdown", len(rows))
	}
	if c.ack.ackedUpTo() != 7 {
		t.Fatalf("acked up to %d", c.ack.ackedUpTo())
	}
}

func TestShutdownWhileClickHouseDownDoesNotAckOrHang(t *testing.T) {
	h := start(t, Config{BatchSize: 1000, FlushInterval: time.Hour, ShutdownTimeout: 100 * time.Millisecond})
	h.w.setDown(true)
	c := h.b.next(t)
	c.deliver(body(t, uuidN(1)), amqpx.MessageType)
	eventually(t, "received", func() bool { return len(c.ch) == 0 })
	begin := time.Now()
	h.stop(t)
	if el := time.Since(begin); el > 2*time.Second {
		t.Fatalf("shutdown took %v", el)
	}
	if c.ack.ackedUpTo() != 0 {
		t.Fatal("acked a batch that was never written")
	}
}

func TestReconnectAfterChannelClosed(t *testing.T) {
	h := start(t, Config{BatchSize: 2, FlushInterval: time.Hour})
	c1 := h.b.next(t)
	c1.deliver(body(t, uuidN(1)), amqpx.MessageType)
	close(c1.ch) // broker went away; the pending batch is dropped unacked

	c2 := h.b.next(t)
	select {
	case <-c1.closed:
	case <-time.After(time.Second):
		t.Fatal("old connection not closed")
	}
	if c1.ack.ackedUpTo() != 0 {
		t.Fatal("acked on a dead channel")
	}
	// RabbitMQ redelivers the unacked message on the new connection.
	c2.ch <- amqp.Delivery{Acknowledger: c2.ack, DeliveryTag: 1, Redelivered: true, Body: body(t, uuidN(1)), Type: amqpx.MessageType}
	c2.tag = 1
	c2.deliver(body(t, uuidN(2)), amqpx.MessageType)
	eventually(t, "redelivered batch acked", func() bool { return c2.ack.ackedUpTo() == 2 })
	if rows, _ := h.w.snapshot(); len(rows) != 2 {
		t.Fatalf("rows %d", len(rows))
	}
	if h.c.Stats.Redelivered.Load() != 1 {
		t.Fatalf("redelivered stat %d", h.c.Stats.Redelivered.Load())
	}
}

func TestEnrichmentApplied(t *testing.T) {
	h := start(t, Config{BatchSize: 1, FlushInterval: time.Hour})
	c := h.b.next(t)
	b, _ := json.Marshal(event.Click{
		Schema: 1, EventID: uuidN(1), ReceivedAt: time.Now().UTC(), Method: "HEAD",
		UserAgent: "Mozilla/5.0", TargetURL: "https://Shop.example/p", IP: "203.0.113.77",
	})
	c.deliver(b, amqpx.MessageType)
	eventually(t, "row written", func() bool { rows, _ := h.w.snapshot(); return len(rows) == 1 })
	rows, _ := h.w.snapshot()
	r := rows[0]
	if r.IsBot != 1 || r.BotReason != enrich.BotHead || r.TargetHost != "shop.example" || r.IPTrunc.String() != "203.0.113.0" {
		t.Fatalf("row not enriched: %+v", r)
	}
}
