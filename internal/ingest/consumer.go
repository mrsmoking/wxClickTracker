// Package ingest consumes click events from RabbitMQ, enriches them and
// writes them to ClickHouse in batches.
//
// Delivery guarantees: a message is acked only after the batch containing it
// was inserted. A crash or disconnect before the ack makes RabbitMQ redeliver
// it, so rows can be inserted twice; the clicks table is a ReplacingMergeTree
// keyed by event_id and collapses such duplicates.
package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/mrsmoking/wxClickTracker/internal/amqpx"
	"github.com/mrsmoking/wxClickTracker/internal/enrich"
	"github.com/mrsmoking/wxClickTracker/internal/event"
	"github.com/mrsmoking/wxClickTracker/internal/logging"
)

// Writer persists rows (store.ClickHouse).
type Writer interface {
	Write(ctx context.Context, rows []enrich.Row) error
}

// Dialer starts consuming; closing the Closer stops it.
type Dialer func(ctx context.Context) (<-chan amqp.Delivery, io.Closer, error)

// Config tunes the consumer. Zero values get defaults.
type Config struct {
	BatchSize       int           // rows per insert; also the AMQP prefetch. Default 5000
	FlushInterval   time.Duration // max age of a partial batch. Default 1s
	ShutdownTimeout time.Duration // final flush budget. Default 30s
	BackoffMin      time.Duration // insert/reconnect backoff. Default 200ms
	BackoffMax      time.Duration // default 10s
}

func (c *Config) defaults() {
	if c.BatchSize <= 0 {
		c.BatchSize = 5000
	}
	if c.FlushInterval <= 0 {
		c.FlushInterval = time.Second
	}
	if c.ShutdownTimeout <= 0 {
		c.ShutdownTimeout = 30 * time.Second
	}
	if c.BackoffMin <= 0 {
		c.BackoffMin = 200 * time.Millisecond
	}
	if c.BackoffMax <= 0 {
		c.BackoffMax = 10 * time.Second
	}
}

// Stats for metrics.
type Stats struct {
	Inserted     atomic.Uint64 // rows written
	Batches      atomic.Uint64 // successful inserts
	InsertErrors atomic.Uint64 // failed insert attempts (retried)
	Poison       atomic.Uint64 // undecodable messages sent to the DLQ
	Redelivered  atomic.Uint64 // messages RabbitMQ delivered more than once
	Bots         atomic.Uint64 // rows classified as bots
	LastInsert   atomic.Int64  // unix seconds of the last successful insert
}

// Hooks are optional observation callbacks (metrics). Set before Run.
type Hooks struct {
	BatchWritten func(rows int, took time.Duration) // after each successful insert
	Bot          func(reason string)                // per row classified as a bot
}

// Consumer is the ingest loop. Run must be called once.
type Consumer struct {
	cfg      Config
	dial     Dialer
	w        Writer
	enr      enrich.Enricher
	log      *slog.Logger
	onState  func(consuming bool)
	warnings *logging.Throttle

	Stats Stats
	Hooks Hooks
}

// New creates a Consumer. onState (optional) reports whether it is consuming,
// for readiness.
func New(cfg Config, dial Dialer, w Writer, enr enrich.Enricher, log *slog.Logger, onState func(bool)) *Consumer {
	cfg.defaults()
	enrich.Prepare()
	if onState == nil {
		onState = func(bool) {}
	}
	return &Consumer{
		cfg: cfg, dial: dial, w: w, enr: enr, log: log, onState: onState,
		warnings: logging.NewThrottle(log, 10*time.Second),
	}
}

var errDeliveriesClosed = errors.New("delivery channel closed")

// Run consumes until ctx is cancelled, reconnecting as needed. On shutdown the
// current batch is flushed within ShutdownTimeout; anything not acked by then
// is returned to the queue when the connection closes.
func (c *Consumer) Run(ctx context.Context) error {
	backoff := c.cfg.BackoffMin
	for ctx.Err() == nil {
		deliveries, closer, err := c.dial(ctx)
		if err != nil {
			wait := jitter(backoff)
			c.warn("broker unavailable", "err", err, "retry_in", wait.String())
			sleep(ctx, wait)
			backoff = min(backoff*2, c.cfg.BackoffMax)
			continue
		}
		backoff = c.cfg.BackoffMin
		c.log.Info("consuming")
		c.onState(true)
		err = c.consume(ctx, deliveries)
		c.onState(false)
		_ = closer.Close()
		if err != nil && ctx.Err() == nil {
			c.warn("consumer stopped, reconnecting", "err", err)
		}
	}
	return nil
}

func (c *Consumer) consume(ctx context.Context, deliveries <-chan amqp.Delivery) error {
	var (
		pending = make([]amqp.Delivery, 0, c.cfg.BatchSize)
		rows    = make([]enrich.Row, 0, c.cfg.BatchSize)
		ticker  = time.NewTicker(c.cfg.FlushInterval)
	)
	defer ticker.Stop()

	flush := func(ctx context.Context) error {
		if len(pending) == 0 {
			return nil
		}
		if err := c.writeWithRetry(ctx, rows); err != nil {
			return err
		}
		// One multiple-ack covers the whole batch: tags are sequential on
		// this channel and every earlier tag was either batched or nacked.
		if err := pending[len(pending)-1].Ack(true); err != nil {
			// Channel died after the insert: RabbitMQ will redeliver and
			// ReplacingMergeTree will collapse the duplicates.
			return fmt.Errorf("ack: %w", err)
		}
		c.Stats.Inserted.Add(uint64(len(rows)))
		c.Stats.Batches.Add(1)
		c.Stats.LastInsert.Store(time.Now().Unix())
		pending, rows = pending[:0], rows[:0]
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			sctx, cancel := context.WithTimeout(context.Background(), c.cfg.ShutdownTimeout)
			err := flush(sctx)
			cancel()
			if err == nil && len(rows) == 0 {
				c.log.Info("final batch flushed")
			}
			return err

		case d, ok := <-deliveries:
			if !ok {
				return errDeliveriesClosed
			}
			if d.Redelivered {
				c.Stats.Redelivered.Add(1)
			}
			ev, err := decode(d)
			if err != nil {
				// Poison: retrying cannot help. Straight to the DLQ.
				c.Stats.Poison.Add(1)
				c.warn("poison message sent to DLQ", "err", err, "message_id", d.MessageId)
				if nerr := d.Nack(false, false); nerr != nil {
					return fmt.Errorf("nack: %w", nerr)
				}
				continue
			}
			row := c.enr.Row(ev)
			if row.IsBot == 1 {
				c.Stats.Bots.Add(1)
				if c.Hooks.Bot != nil {
					c.Hooks.Bot(row.BotReason)
				}
			}
			pending = append(pending, d)
			rows = append(rows, row)
			if len(pending) >= c.cfg.BatchSize {
				if err := flush(ctx); err != nil {
					return err
				}
			}

		case <-ticker.C:
			if err := flush(ctx); err != nil {
				return err
			}
		}
	}
}

// writeWithRetry retries until the insert succeeds or ctx ends. While
// ClickHouse is down the batch stays unacked and prefetch stops further
// deliveries: RabbitMQ absorbs the backlog, which is its job here.
func (c *Consumer) writeWithRetry(ctx context.Context, rows []enrich.Row) error {
	backoff := c.cfg.BackoffMin
	for {
		start := time.Now()
		err := c.w.Write(ctx, rows)
		if err == nil {
			if c.Hooks.BatchWritten != nil {
				c.Hooks.BatchWritten(len(rows), time.Since(start))
			}
			return nil
		}
		c.Stats.InsertErrors.Add(1)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		wait := jitter(backoff)
		c.warn("clickhouse insert failed, retrying", "err", err, "rows", len(rows), "retry_in", wait.String())
		if !sleep(ctx, wait) {
			return ctx.Err()
		}
		backoff = min(backoff*2, c.cfg.BackoffMax)
	}
}

// decode validates a delivery. Anything that could make a whole ClickHouse
// insert fail (bad UUID, zero time) is rejected here, per message.
func decode(d amqp.Delivery) (event.Click, error) {
	var ev event.Click
	if d.Type != "" && d.Type != amqpx.MessageType {
		return ev, fmt.Errorf("unknown message type %q", d.Type)
	}
	if err := json.Unmarshal(d.Body, &ev); err != nil {
		return ev, fmt.Errorf("decode: %w", err)
	}
	if ev.Schema != event.SchemaVersion {
		return ev, fmt.Errorf("unsupported schema %d", ev.Schema)
	}
	if _, err := uuid.Parse(ev.EventID); err != nil {
		return ev, fmt.Errorf("bad event_id %q", ev.EventID)
	}
	if ev.ReceivedAt.IsZero() {
		return ev, errors.New("missing received_at")
	}
	return ev, nil
}

// warn logs at most once per 10s per distinct message.
func (c *Consumer) warn(msg string, args ...any) {
	c.warnings.Warn(msg, args...)
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func jitter(d time.Duration) time.Duration {
	return d/2 + rand.N(d/2+1) // #nosec G404 -- backoff jitter
}
