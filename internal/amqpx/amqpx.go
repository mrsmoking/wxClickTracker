// Package amqpx wraps RabbitMQ: shared queue topology and a publisher-confirm
// sink used by the tracker.
package amqpx

import (
	"context"
	"errors"
	"fmt"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	// RoutingKey of click events on the clicks exchange.
	RoutingKey = "click"
	// MessageType is set on every message; consumers reject unknown types.
	MessageType = "click.v1"
	// DeliveryLimit: after this many failed deliveries a quorum queue
	// dead-letters the message (poison message protection).
	DeliveryLimit = 5
)

// Topology names the exchange/queue pair. The DLX and DLQ derive from them.
type Topology struct {
	Exchange string
	Queue    string
}

func (t Topology) dlx() string { return t.Exchange + ".dlx" }
func (t Topology) dlq() string { return t.Queue + ".dlq" }

// Declare idempotently declares the topology. Both binaries call it, so
// whichever starts first creates it and events are never published into a
// void (an unbound exchange silently drops messages).
//
//	clicks (direct) ──click──▶ clicks (quorum, delivery-limit 5) ──dead-letter──▶ clicks.dlx (fanout) ─▶ clicks.dlq
func Declare(ch *amqp.Channel, t Topology) error {
	if err := ch.ExchangeDeclare(t.dlx(), amqp.ExchangeFanout, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare dlx: %w", err)
	}
	if _, err := ch.QueueDeclare(t.dlq(), true, false, false, false, amqp.Table{
		amqp.QueueTypeArg: amqp.QueueTypeQuorum,
	}); err != nil {
		return fmt.Errorf("declare dlq: %w", err)
	}
	if err := ch.QueueBind(t.dlq(), "", t.dlx(), false, nil); err != nil {
		return fmt.Errorf("bind dlq: %w", err)
	}
	if err := ch.ExchangeDeclare(t.Exchange, amqp.ExchangeDirect, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare exchange: %w", err)
	}
	if _, err := ch.QueueDeclare(t.Queue, true, false, false, false, amqp.Table{
		amqp.QueueTypeArg:        amqp.QueueTypeQuorum,
		"x-dead-letter-exchange": t.dlx(),
		"x-delivery-limit":       DeliveryLimit,
	}); err != nil {
		return fmt.Errorf("declare queue: %w", err)
	}
	if err := ch.QueueBind(t.Queue, RoutingKey, t.Exchange, false, nil); err != nil {
		return fmt.Errorf("bind queue: %w", err)
	}
	return nil
}

// Dial opens a connection with sane defaults: heartbeats detect dead peers
// in ~20s, the connection name shows up in the management UI.
func Dial(url, name string) (*amqp.Connection, error) {
	return amqp.DialConfig(url, amqp.Config{
		Heartbeat:  10 * time.Second,
		Dial:       amqp.DefaultDial(5 * time.Second),
		Properties: amqp.Table{"connection_name": name},
	})
}

// Consume connects, declares the topology and starts a manual-ack consumer
// with the given prefetch. Closing the returned connection stops delivery;
// unacknowledged messages go back to the queue.
func Consume(url, name string, t Topology, prefetch int) (<-chan amqp.Delivery, *amqp.Connection, error) {
	conn, err := Dial(url, name)
	if err != nil {
		return nil, nil, err
	}
	fail := func(err error) (<-chan amqp.Delivery, *amqp.Connection, error) {
		_ = conn.Close()
		return nil, nil, err
	}
	ch, err := conn.Channel()
	if err != nil {
		return fail(err)
	}
	if err := Declare(ch, t); err != nil {
		return fail(err)
	}
	if err := ch.Qos(prefetch, 0, false); err != nil {
		return fail(fmt.Errorf("qos: %w", err))
	}
	deliveries, err := ch.Consume(t.Queue, name, false, false, false, false, nil)
	if err != nil {
		return fail(fmt.Errorf("consume: %w", err))
	}
	return deliveries, conn, nil
}

// Message is one event to publish.
type Message struct {
	ID        string
	Timestamp time.Time
	Body      []byte
}

// ErrNacked means the broker refused responsibility for a message.
var ErrNacked = errors.New("broker nacked message")

// Sink publishes with publisher confirms over one connection. It is not safe
// for concurrent use; the tracker has a single publisher goroutine.
type Sink struct {
	conn   *amqp.Connection
	ch     *amqp.Channel
	topo   Topology
	closed chan struct{}
}

// DialSink connects, enables confirms and declares the topology.
func DialSink(url, name string, t Topology) (*Sink, error) {
	conn, err := Dial(url, name)
	if err != nil {
		return nil, err
	}
	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := ch.Confirm(false); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("enable confirms: %w", err)
	}
	if err := Declare(ch, t); err != nil {
		_ = conn.Close()
		return nil, err
	}
	s := &Sink{conn: conn, ch: ch, topo: t, closed: make(chan struct{})}
	connErr := conn.NotifyClose(make(chan *amqp.Error, 1))
	chErr := ch.NotifyClose(make(chan *amqp.Error, 1))
	go func() {
		select {
		case <-connErr:
		case <-chErr:
		}
		close(s.closed)
	}()
	return s, nil
}

// Publish sends all messages and returns nil only after the broker confirmed
// every one of them (i.e. they are persisted on a quorum of nodes).
func (s *Sink) Publish(ctx context.Context, msgs []Message) error {
	pending := make([]*amqp.DeferredConfirmation, 0, len(msgs))
	for _, m := range msgs {
		dc, err := s.ch.PublishWithDeferredConfirmWithContext(ctx, s.topo.Exchange, RoutingKey, false, false, amqp.Publishing{
			ContentType:  "application/json",
			DeliveryMode: amqp.Persistent,
			MessageId:    m.ID,
			Timestamp:    m.Timestamp,
			Type:         MessageType,
			Body:         m.Body,
		})
		if err != nil {
			return fmt.Errorf("publish: %w", err)
		}
		pending = append(pending, dc)
	}
	for _, dc := range pending {
		ok, err := dc.WaitContext(ctx)
		if err != nil {
			return fmt.Errorf("await confirm: %w", err)
		}
		if !ok {
			return ErrNacked
		}
	}
	return nil
}

// Closed is closed when the connection or channel dies.
func (s *Sink) Closed() <-chan struct{} { return s.closed }

// Close closes the connection.
func (s *Sink) Close() error {
	if s.conn.IsClosed() {
		return nil
	}
	return s.conn.Close()
}
