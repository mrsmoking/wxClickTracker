package publisher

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

	"github.com/mrsmoking/wxClickTracker/internal/amqpx"
	"github.com/mrsmoking/wxClickTracker/internal/event"
	"github.com/mrsmoking/wxClickTracker/internal/spool"
)

// broker is a fake RabbitMQ: it can be up or down, and records confirmed ids.
type broker struct {
	mu        sync.Mutex
	up        bool
	failNext  int // fail this many Publish calls (connection stays up)
	confirmed map[string]int
	sinks     []*fakeSink
}

func newBroker(up bool) *broker { return &broker{up: up, confirmed: map[string]int{}} }

func (b *broker) dial(context.Context) (Sink, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.up {
		return nil, errors.New("connection refused")
	}
	s := &fakeSink{b: b, closed: make(chan struct{})}
	b.sinks = append(b.sinks, s)
	return s, nil
}

func (b *broker) setUp(up bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.up = up
	if !up {
		for _, s := range b.sinks {
			s.kill()
		}
		b.sinks = nil
	}
}

func (b *broker) ids() map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]int, len(b.confirmed))
	for k, v := range b.confirmed {
		out[k] = v
	}
	return out
}

type fakeSink struct {
	b      *broker
	once   sync.Once
	closed chan struct{}
}

func (s *fakeSink) kill() { s.once.Do(func() { close(s.closed) }) }

func (s *fakeSink) Publish(_ context.Context, msgs []amqpx.Message) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	select {
	case <-s.closed:
		return errors.New("channel closed")
	default:
	}
	if s.b.failNext > 0 {
		s.b.failNext--
		return amqpx.ErrNacked
	}
	for _, m := range msgs {
		var ev event.Click
		if err := json.Unmarshal(m.Body, &ev); err != nil || ev.EventID != m.ID {
			return fmt.Errorf("bad message body for %s", m.ID)
		}
		s.b.confirmed[m.ID]++
	}
	return nil
}

func (s *fakeSink) Closed() <-chan struct{} { return s.closed }
func (s *fakeSink) Close() error            { s.kill(); return nil }

type harness struct {
	t      *testing.T
	b      *broker
	p      *Publisher
	sp     *spool.Spool
	dir    string
	cancel context.CancelFunc
	done   chan error
}

func start(t *testing.T, b *broker, cfg Config, spoolMax int64) *harness {
	t.Helper()
	dir := t.TempDir()
	sp, err := spool.Open(dir, spoolMax, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ReplayInterval = 10 * time.Millisecond
	cfg.BackoffMin = 5 * time.Millisecond
	cfg.BackoffMax = 20 * time.Millisecond
	p := New(cfg, b.dial, sp, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{t: t, b: b, p: p, sp: sp, dir: dir, cancel: cancel, done: make(chan error, 1)}
	go func() { h.done <- p.Run(ctx) }()
	t.Cleanup(func() { _ = h.stop() })
	return h
}

func (h *harness) stop() error {
	if h.cancel == nil {
		return nil
	}
	h.cancel()
	h.cancel = nil
	select {
	case err := <-h.done:
		return err
	case <-time.After(5 * time.Second):
		h.t.Fatal("Run did not return")
		return nil
	}
}

func (h *harness) emit(n int, prefix string) []string {
	ids := make([]string, n)
	for i := range n {
		ids[i] = fmt.Sprintf("%s-%04d", prefix, i)
		h.p.Emit(event.Click{Schema: 1, EventID: ids[i], ReceivedAt: time.Now().UTC(), AccountID: 1})
	}
	return ids
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func allConfirmed(b *broker, ids []string) func() bool {
	return func() bool {
		got := b.ids()
		for _, id := range ids {
			if got[id] == 0 {
				return false
			}
		}
		return true
	}
}

func TestHappyPath(t *testing.T) {
	b := newBroker(true)
	h := start(t, b, Config{BatchSize: 50}, 1<<20)
	eventually(t, "connected", h.p.Connected)
	ids := h.emit(1000, "ok")
	eventually(t, "all confirmed", allConfirmed(b, ids))
	if h.p.Stats.Spooled.Load() != 0 || h.p.Stats.Dropped.Load() != 0 {
		t.Fatalf("unexpected spool/drop: %+v", &h.p.Stats)
	}
}

func TestBrokerDownAtStartThenRecovers(t *testing.T) {
	b := newBroker(false)
	h := start(t, b, Config{}, 1<<20)
	ids := h.emit(300, "down")
	eventually(t, "events spooled", func() bool { return h.p.Stats.Spooled.Load() == 300 })
	if h.p.Connected() {
		t.Fatal("connected to a down broker")
	}

	b.setUp(true)
	eventually(t, "replayed after recovery", allConfirmed(b, ids))
	eventually(t, "spool emptied", func() bool { return !h.sp.Pending() })
	if got := h.p.Stats.Replayed.Load(); got != 300 {
		t.Fatalf("replayed %d, want 300", got)
	}
}

func TestConnectionLostMidStream(t *testing.T) {
	b := newBroker(true)
	h := start(t, b, Config{BatchSize: 10}, 1<<20)
	eventually(t, "connected", h.p.Connected)
	first := h.emit(100, "before")
	eventually(t, "first wave confirmed", allConfirmed(b, first))

	b.setUp(false)
	eventually(t, "disconnect noticed", func() bool { return !h.p.Connected() })
	second := h.emit(100, "during")
	eventually(t, "second wave spooled", func() bool { return h.p.Stats.Spooled.Load() >= 100 })

	b.setUp(true)
	eventually(t, "second wave replayed", allConfirmed(b, second))
	eventually(t, "spool emptied", func() bool { return !h.sp.Pending() })
}

func TestFailedBatchIsSpooledAndRetried(t *testing.T) {
	b := newBroker(true)
	b.failNext = 1
	h := start(t, b, Config{BatchSize: 1000}, 1<<20)
	eventually(t, "connected", h.p.Connected)
	ids := h.emit(50, "nack")
	eventually(t, "nacked batch eventually confirmed", allConfirmed(b, ids))
	if h.p.Stats.PublishErrors.Load() == 0 {
		t.Fatal("expected a publish error")
	}
}

func TestBufferOverflowSpoolsInsteadOfBlocking(t *testing.T) {
	b := newBroker(false)                           // nothing drains the buffer except the backoff loop
	h := start(t, b, Config{BufferSize: 10}, 1<<24) // 5000 events ≈ 1.7 MB
	begin := time.Now()
	ids := h.emit(5000, "burst")
	if el := time.Since(begin); el > time.Second {
		t.Fatalf("Emit blocked: %v for 5000 events", el)
	}
	eventually(t, "all spooled", func() bool { return h.p.Stats.Spooled.Load() == 5000 })
	if h.p.Stats.Overflow.Load() == 0 {
		t.Fatal("expected overflow")
	}
	b.setUp(true)
	eventually(t, "all delivered", allConfirmed(b, ids))
}

func TestSpoolFullDropsAndCounts(t *testing.T) {
	b := newBroker(false)
	h := start(t, b, Config{}, 2_000) // ~20 events
	h.emit(200, "full")
	eventually(t, "drops counted", func() bool {
		return h.p.Stats.Spooled.Load()+h.p.Stats.Dropped.Load() == 200 && h.p.Stats.Dropped.Load() > 0
	})
}

func TestShutdownFlushesToBroker(t *testing.T) {
	b := newBroker(true)
	h := start(t, b, Config{}, 1<<20)
	eventually(t, "connected", h.p.Connected)
	ids := h.emit(2000, "shutdown")
	if err := h.stop(); err != nil {
		t.Fatal(err)
	}
	if !allConfirmed(b, ids)() {
		t.Fatalf("not all events flushed: confirmed %d of %d (spooled %d)",
			len(b.ids()), len(ids), h.p.Stats.Spooled.Load())
	}
	h.p.Emit(event.Click{EventID: "late"}) // after close → spool, never lost
	if h.p.Stats.Spooled.Load() != 1 {
		t.Fatalf("late event not spooled: %d", h.p.Stats.Spooled.Load())
	}
}

func TestShutdownWithBrokerDownSpoolsAndNextRunReplays(t *testing.T) {
	b := newBroker(false)
	h := start(t, b, Config{}, 1<<20)
	ids := h.emit(500, "restart")
	if err := h.stop(); err != nil {
		t.Fatal(err)
	}
	if got := h.p.Stats.Spooled.Load(); got != 500 {
		t.Fatalf("spooled %d, want 500", got)
	}

	// "Restart the process" on the same spool directory.
	b.setUp(true)
	sp, err := spool.Open(h.dir, 1<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	p2 := New(Config{ReplayInterval: 10 * time.Millisecond}, b.dial, sp, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p2.Run(ctx) }()
	eventually(t, "replayed after restart", allConfirmed(b, ids))
	cancel()
	<-done
}

func TestConcurrentEmit(t *testing.T) {
	b := newBroker(true)
	h := start(t, b, Config{BufferSize: 100}, 1<<24)
	eventually(t, "connected", h.p.Connected)
	var wg sync.WaitGroup
	var all []string
	var mu sync.Mutex
	for g := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids := h.emit(500, fmt.Sprintf("g%02d", g))
			mu.Lock()
			all = append(all, ids...)
			mu.Unlock()
		}()
	}
	wg.Wait()
	eventually(t, "8000 events delivered", allConfirmed(b, all))
	if d := h.p.Stats.Dropped.Load(); d != 0 {
		t.Fatalf("dropped %d", d)
	}
}
