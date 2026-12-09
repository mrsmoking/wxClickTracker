// Package publisher moves click events from request goroutines to RabbitMQ
// without ever blocking a redirect.
//
//	Emit ──non-blocking──▶ buffer (chan) ──▶ run loop ──batch + confirms──▶ broker
//	  │ buffer full                              │ broker down / publish failed
//	  └──────────────▶ disk spool ◀──────────────┘
//	                       └──── replayed when the broker is back (when idle)
//
// Delivery is at-least-once: a batch that failed mid-way is spooled whole and
// may be re-sent; the ingester deduplicates by event_id.
package publisher

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mrsmoking/wxClickTracker/internal/amqpx"
	"github.com/mrsmoking/wxClickTracker/internal/event"
	"github.com/mrsmoking/wxClickTracker/internal/logging"
	"github.com/mrsmoking/wxClickTracker/internal/spool"
)

// Sink is a broker connection. amqpx.Sink implements it.
type Sink interface {
	Publish(ctx context.Context, msgs []amqpx.Message) error
	Closed() <-chan struct{}
	Close() error
}

// Dialer opens a new Sink.
type Dialer func(ctx context.Context) (Sink, error)

// Config tunes the publisher. Zero values get defaults.
type Config struct {
	BufferSize     int           // in-memory events; default 50_000
	BatchSize      int           // events per confirm round-trip; default 200
	PublishTimeout time.Duration // per batch; default 5s
	ReplayChunk    int           // spooled events per replay step; default 500
	ReplayInterval time.Duration // how often an idle loop checks the spool; default 1s
	BackoffMin     time.Duration // reconnect backoff; default 200ms
	BackoffMax     time.Duration // default 10s
	FlushTimeout   time.Duration // total time for the shutdown flush to the broker; default 10s
}

func (c *Config) defaults() {
	setDefault(&c.BufferSize, 50_000)
	setDefault(&c.BatchSize, 200)
	setDefault(&c.PublishTimeout, 5*time.Second)
	setDefault(&c.ReplayChunk, 500)
	setDefault(&c.ReplayInterval, time.Second)
	setDefault(&c.BackoffMin, 200*time.Millisecond)
	setDefault(&c.BackoffMax, 10*time.Second)
	setDefault(&c.FlushTimeout, 10*time.Second)
}

func setDefault[T int | time.Duration](v *T, def T) {
	if *v <= 0 {
		*v = def
	}
}

// Stats are monotonically increasing counters (plus gauges) for metrics.
type Stats struct {
	Published     atomic.Uint64 // confirmed by the broker (live + replayed)
	Replayed      atomic.Uint64 // subset of Published that came from the spool
	Spooled       atomic.Uint64 // written to disk
	Overflow      atomic.Uint64 // buffer was full at Emit (subset of Spooled/Dropped)
	Dropped       atomic.Uint64 // lost: spool full or failing
	PublishErrors atomic.Uint64 // failed batches
	CorruptLines  atomic.Uint64 // undecodable spool lines skipped
}

// Publisher is safe for concurrent Emit calls; Run must be called once.
type Publisher struct {
	cfg   Config
	dial  Dialer
	spool *spool.Spool
	log   *slog.Logger

	in        chan event.Click
	mu        sync.RWMutex // guards closed vs. sends on in
	closed    bool
	connected atomic.Bool
	warnings  *logging.Throttle

	Stats Stats
}

// New creates a Publisher. sp must be open; the Publisher closes it.
func New(cfg Config, dial Dialer, sp *spool.Spool, log *slog.Logger) *Publisher {
	cfg.defaults()
	return &Publisher{
		cfg:   cfg,
		dial:  dial,
		spool: sp,
		log:   log,
		in:    make(chan event.Click, cfg.BufferSize),

		warnings: logging.NewThrottle(log, 10*time.Second),
	}
}

// Emit hands an event over without blocking on the network. In the worst
// case it costs one buffered file write (buffer full).
func (p *Publisher) Emit(ev event.Click) {
	p.mu.RLock()
	if !p.closed {
		select {
		case p.in <- ev:
			p.mu.RUnlock()
			return
		default:
			p.Stats.Overflow.Add(1)
		}
	}
	p.mu.RUnlock()
	p.toSpool(ev)
}

// Connected reports whether a broker connection is up.
func (p *Publisher) Connected() bool { return p.connected.Load() }

// BufferLen is the number of events waiting in memory.
func (p *Publisher) BufferLen() int { return len(p.in) }

// SpoolBytes is the size of the disk spool.
func (p *Publisher) SpoolBytes() int64 { return p.spool.Bytes() }

// Run publishes until ctx is cancelled, then flushes: buffered events go to
// the broker if connected (bounded by PublishTimeout per batch), otherwise to
// the spool. Stop calling Emit before cancelling ctx.
func (p *Publisher) Run(ctx context.Context) error {
	backoff := p.cfg.BackoffMin
	for ctx.Err() == nil {
		sink, err := p.dial(ctx)
		if err != nil {
			wait := jitter(backoff)
			p.warn("broker unavailable, spooling events", "err", err, "retry_in", wait.String())
			p.spoolWhileWaiting(ctx, wait)
			backoff = min(backoff*2, p.cfg.BackoffMax)
			continue
		}
		backoff = p.cfg.BackoffMin
		p.connected.Store(true)
		p.log.Info("broker connected")
		err = p.serve(ctx, sink)
		p.connected.Store(false)
		_ = sink.Close()
		if err != nil {
			p.warn("broker connection lost", "err", err)
		}
	}
	p.closeIntake()
	p.spoolRest()
	return p.spool.Close()
}

var errConnClosed = errors.New("connection closed")

func (p *Publisher) serve(ctx context.Context, sink Sink) error {
	tick := time.NewTicker(p.cfg.ReplayInterval)
	defer tick.Stop()
	var rp *replay
	defer func() {
		if rp != nil {
			_ = rp.r.Close()
		}
	}()
	batch := make([]event.Click, 0, p.cfg.BatchSize)

	for {
		// Live events first: they are what the buffer protects.
		select {
		case <-ctx.Done():
			return p.flush(sink)
		case <-sink.Closed():
			return errConnClosed
		case ev := <-p.in:
			if err := p.publishLive(sink, p.fill(append(batch[:0], ev))); err != nil {
				return err
			}
			continue
		default:
		}

		// Idle: replay the spool step by step, re-checking live traffic between steps.
		if rp != nil || p.spool.Pending() {
			var err error
			if rp, err = p.replayStep(sink, rp); err != nil {
				return err
			}
			continue
		}

		select {
		case <-ctx.Done():
			return p.flush(sink)
		case <-sink.Closed():
			return errConnClosed
		case ev := <-p.in:
			if err := p.publishLive(sink, p.fill(append(batch[:0], ev))); err != nil {
				return err
			}
		case <-tick.C:
		}
	}
}

// fill tops a batch up with whatever is already buffered, without waiting.
func (p *Publisher) fill(batch []event.Click) []event.Click {
	for len(batch) < p.cfg.BatchSize {
		select {
		case ev := <-p.in:
			batch = append(batch, ev)
		default:
			return batch
		}
	}
	return batch
}

func (p *Publisher) publishLive(sink Sink, batch []event.Click) error {
	msgs := make([]amqpx.Message, 0, len(batch))
	for _, ev := range batch {
		body, err := json.Marshal(ev)
		if err != nil { // cannot happen for this struct; never lose silently
			p.Stats.Dropped.Add(1)
			p.warn("marshal event", "err", err)
			continue
		}
		msgs = append(msgs, amqpx.Message{ID: ev.EventID, Timestamp: ev.ReceivedAt, Body: body})
	}
	if err := p.publish(sink, msgs); err != nil {
		p.spoolMessages(msgs)
		return err
	}
	return nil
}

func (p *Publisher) publish(sink Sink, msgs []amqpx.Message) error {
	if len(msgs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), p.cfg.PublishTimeout)
	defer cancel()
	if err := sink.Publish(ctx, msgs); err != nil {
		p.Stats.PublishErrors.Add(1)
		return err
	}
	p.Stats.Published.Add(uint64(len(msgs)))
	return nil
}

// flush publishes everything still buffered on shutdown. On failure or when
// FlushTimeout runs out, the rest goes to the spool via spoolRest: a slow
// broker must not hold up process exit.
func (p *Publisher) flush(sink Sink) error {
	p.closeIntake()
	deadline := time.Now().Add(p.cfg.FlushTimeout)
	batch := make([]event.Click, 0, p.cfg.BatchSize)
	for time.Now().Before(deadline) {
		batch = p.fill(batch[:0])
		if len(batch) == 0 {
			return nil
		}
		if err := p.publishLive(sink, batch); err != nil {
			return err
		}
	}
	p.warn("shutdown flush timed out, spooling the rest", "buffered", len(p.in))
	return nil
}

type replay struct {
	path string
	r    *spool.Reader
}

// replayStep publishes up to ReplayChunk events of the oldest segment and
// removes the segment once fully confirmed. On error the segment stays and is
// replayed from the start next time (duplicates are fine, loss is not).
func (p *Publisher) replayStep(sink Sink, rp *replay) (*replay, error) {
	if rp == nil {
		path, ok, err := p.spool.Oldest()
		if err != nil || !ok {
			return nil, err
		}
		r, err := spool.OpenReader(path)
		if err != nil {
			return nil, err
		}
		rp = &replay{path: path, r: r}
	}

	msgs := make([]amqpx.Message, 0, p.cfg.ReplayChunk)
	eof := false
	for len(msgs) < p.cfg.ReplayChunk {
		line, ok, err := rp.r.Next()
		if err != nil {
			_ = rp.r.Close()
			return nil, err
		}
		if !ok {
			eof = true
			break
		}
		var ev event.Click
		if err := json.Unmarshal(line, &ev); err != nil || ev.EventID == "" {
			p.Stats.CorruptLines.Add(1) // e.g. torn last line after a crash
			continue
		}
		msgs = append(msgs, amqpx.Message{
			ID: ev.EventID, Timestamp: ev.ReceivedAt, Body: append([]byte(nil), line...),
		})
	}

	if err := p.publish(sink, msgs); err != nil {
		_ = rp.r.Close()
		return nil, err
	}
	p.Stats.Replayed.Add(uint64(len(msgs)))
	if !eof {
		return rp, nil
	}
	_ = rp.r.Close()
	if err := p.spool.Remove(rp.path); err != nil {
		return nil, err
	}
	p.log.Info("spool segment replayed", "segment", rp.path)
	return nil, nil
}

// spoolWhileWaiting keeps the buffer from filling up during reconnect backoff.
func (p *Publisher) spoolWhileWaiting(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			return
		case ev := <-p.in:
			p.toSpool(p.fill([]event.Click{ev})...)
		}
	}
}

func (p *Publisher) closeIntake() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
}

func (p *Publisher) spoolRest() {
	for {
		batch := p.fill(make([]event.Click, 0, p.cfg.BatchSize))
		if len(batch) == 0 {
			return
		}
		p.toSpool(batch...)
	}
}

func (p *Publisher) toSpool(evs ...event.Click) {
	lines := make([][]byte, 0, len(evs))
	for _, ev := range evs {
		b, err := json.Marshal(ev)
		if err != nil {
			p.Stats.Dropped.Add(1)
			continue
		}
		lines = append(lines, b)
	}
	p.writeSpool(lines)
}

func (p *Publisher) spoolMessages(msgs []amqpx.Message) {
	lines := make([][]byte, len(msgs))
	for i, m := range msgs {
		lines[i] = m.Body
	}
	p.writeSpool(lines)
}

func (p *Publisher) writeSpool(lines [][]byte) {
	if len(lines) == 0 {
		return
	}
	if err := p.spool.Write(lines...); err != nil {
		p.Stats.Dropped.Add(uint64(len(lines)))
		p.warn("events dropped: spool unavailable", "err", err, "count", len(lines))
		return
	}
	p.Stats.Spooled.Add(uint64(len(lines)))
}

// warn logs at most once per 10s per distinct message.
func (p *Publisher) warn(msg string, args ...any) {
	p.warnings.Warn(msg, args...)
}

func jitter(d time.Duration) time.Duration {
	return d/2 + rand.N(d/2+1) // #nosec G404 -- backoff jitter, not security
}
