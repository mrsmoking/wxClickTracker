// Command ingester consumes click events from RabbitMQ, enriches them and
// writes them to ClickHouse in batches.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/mrsmoking/wxClickTracker/internal/amqpx"
	"github.com/mrsmoking/wxClickTracker/internal/config"
	"github.com/mrsmoking/wxClickTracker/internal/enrich"
	"github.com/mrsmoking/wxClickTracker/internal/ingest"
	"github.com/mrsmoking/wxClickTracker/internal/logging"
	"github.com/mrsmoking/wxClickTracker/internal/metrics"
	"github.com/mrsmoking/wxClickTracker/internal/ops"
	"github.com/mrsmoking/wxClickTracker/internal/store"
)

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "ingester:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.LoadIngester()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	log := logging.New("ingester", cfg.LogLevel)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	health := &ops.Health{}
	reg := metrics.NewRegistry("ingester", version)
	adminMux := ops.AdminMux(health)
	adminMux.Handle("GET /metrics", metrics.Handler(reg))
	admin := ops.NewServer(cfg.MetricsAddr, adminMux)
	adminCtx, cancelAdmin := context.WithCancel(context.Background())
	defer cancelAdmin()
	adminDone := make(chan error, 1)
	go func() { adminDone <- ops.Serve(adminCtx, admin, cfg.ShutdownTimeout, log) }()

	// ClickHouse first: consuming without a place to write would only pile up
	// unacked messages. Retry until it is reachable or we are told to stop.
	ch, err := connectClickHouse(ctx, cfg.ClickHouseDSN, log)
	if err != nil {
		cancelAdmin()
		<-adminDone
		return err
	}
	defer func() { _ = ch.Close() }()

	hostname, _ := os.Hostname()
	topo := amqpx.Topology{Exchange: cfg.Exchange, Queue: cfg.Queue}
	consumer := ingest.New(ingest.Config{
		BatchSize:       cfg.BatchSize,
		FlushInterval:   cfg.FlushInterval,
		ShutdownTimeout: cfg.ShutdownTimeout,
	}, func(context.Context) (<-chan amqp.Delivery, io.Closer, error) {
		d, conn, err := amqpx.Consume(cfg.AMQPURL, "ingester-"+hostname, topo, cfg.BatchSize)
		if err != nil {
			return nil, nil, err // avoid a typed-nil io.Closer
		}
		return d, conn, nil
	}, ch, enrich.Enricher{Geo: enrich.NoGeo{}}, log, health.SetReady)
	consumer.Hooks = metrics.NewIngester(reg, consumer, health.Ready)

	log.Info("ingester started",
		"version", version,
		"queue", cfg.Queue,
		"batch_size", cfg.BatchSize,
		"flush_interval", cfg.FlushInterval.String(),
	)

	runErr := consumer.Run(ctx)
	log.Info("ingest stopped",
		"inserted", consumer.Stats.Inserted.Load(),
		"batches", consumer.Stats.Batches.Load(),
		"poison", consumer.Stats.Poison.Load(),
		"insert_errors", consumer.Stats.InsertErrors.Load(),
	)

	cancelAdmin()
	select {
	case <-adminDone:
	case <-time.After(time.Second):
	}
	log.Info("ingester stopped")
	return runErr
}

func connectClickHouse(ctx context.Context, dsn string, log interface {
	Warn(string, ...any)
	Info(string, ...any)
}) (*store.ClickHouse, error) {
	backoff := 500 * time.Millisecond
	for {
		ch, err := store.Open(ctx, dsn)
		if err == nil {
			log.Info("clickhouse connected")
			return ch, nil
		}
		log.Warn("clickhouse unavailable", "err", err, "retry_in", backoff.String())
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 10*time.Second)
	}
}
