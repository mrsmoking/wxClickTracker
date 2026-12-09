// Command tracker is the edge service behind HAProxy: it verifies signed
// tracking links, redirects the contact and emits click events asynchronously.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mrsmoking/wxClickTracker/internal/amqpx"
	"github.com/mrsmoking/wxClickTracker/internal/clientip"
	"github.com/mrsmoking/wxClickTracker/internal/config"
	"github.com/mrsmoking/wxClickTracker/internal/link"
	"github.com/mrsmoking/wxClickTracker/internal/logging"
	"github.com/mrsmoking/wxClickTracker/internal/metrics"
	"github.com/mrsmoking/wxClickTracker/internal/ops"
	"github.com/mrsmoking/wxClickTracker/internal/publisher"
	"github.com/mrsmoking/wxClickTracker/internal/spool"
	"github.com/mrsmoking/wxClickTracker/internal/tracker"
)

const (
	// drainDelay gives HAProxy time to see /readyz fail and stop routing new
	// requests here before the listener closes.
	drainDelay = 3 * time.Second
	// spoolSegmentBytes caps one spool file; replay removes whole segments.
	spoolSegmentBytes = 64 << 20
)

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "tracker:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.LoadTracker()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	log := logging.New("tracker", cfg.LogLevel)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Event pipeline: buffer → RabbitMQ, with the disk spool as fallback.
	sp, err := spool.Open(cfg.SpoolDir, cfg.SpoolMaxSize, spoolSegmentBytes)
	if err != nil {
		return err
	}
	if sp.Pending() {
		log.Info("spool has events from a previous run; they will be replayed", "bytes", sp.Bytes())
	}
	topo := amqpx.Topology{Exchange: cfg.Exchange, Queue: cfg.Queue}
	pub := publisher.New(publisher.Config{
		BufferSize:     cfg.BufferSize,
		BatchSize:      cfg.PublishBatch,
		PublishTimeout: cfg.PublishTimeout,
		FlushTimeout:   cfg.ShutdownTimeout / 2,
	}, func(context.Context) (publisher.Sink, error) {
		s, err := amqpx.DialSink(cfg.AMQPURL, "tracker", topo)
		if err != nil {
			return nil, err // avoid a typed-nil interface
		}
		return s, nil
	}, sp, log)

	if cfg.LegacyEnabled {
		log.Warn("legacy unsigned v0 links are ENABLED: the tracker acts as an open redirect for them")
	}
	reg := metrics.NewRegistry("tracker", version)
	m := metrics.NewTracker(reg, pub)

	health := &ops.Health{}
	click := &tracker.ClickHandler{
		Verifier: link.NewVerifier(cfg.HMACKeys, cfg.LegacyEnabled),
		IPs:      clientip.New(cfg.TrustedProxies),
		Emitter:  pub,
		Log:      log,
		Observe:  m.Observe,
	}
	public := ops.NewServer(cfg.HTTPAddr, tracker.NewMux(m.Instrument(click)))
	adminMux := ops.AdminMux(health)
	adminMux.Handle("GET /metrics", metrics.Handler(reg))
	admin := ops.NewServer(cfg.MetricsAddr, adminMux)

	// Shutdown order matters:
	//   1. readiness off, wait drainDelay (HAProxy stops sending traffic)
	//   2. public server stops        → no more Emit calls
	//   3. publisher flushes          → buffer to broker, or to the spool
	//   4. admin server stops last    → probes answer until the very end
	pubCtx, cancelPub := context.WithCancel(context.Background())
	defer cancelPub()
	pubDone := make(chan error, 1)
	go func() { pubDone <- pub.Run(pubCtx) }()

	adminCtx, cancelAdmin := context.WithCancel(context.Background())
	defer cancelAdmin()
	adminDone := make(chan error, 1)
	go func() { adminDone <- ops.Serve(adminCtx, admin, cfg.ShutdownTimeout, log) }()

	publicCtx, cancelPublic := context.WithCancel(context.Background())
	defer cancelPublic()
	publicDone := make(chan error, 1)
	go func() { publicDone <- ops.Serve(publicCtx, public, cfg.ShutdownTimeout, log) }()

	health.SetReady(true)
	log.Info("tracker started",
		"version", version,
		"http_addr", cfg.HTTPAddr,
		"metrics_addr", cfg.MetricsAddr,
		"hmac_keys", len(cfg.HMACKeys),
		"legacy_enabled", cfg.LegacyEnabled,
	)

	var runErr error
	select {
	case <-ctx.Done():
		log.Info("shutdown signal received, draining", "delay", drainDelay.String())
		health.SetReady(false)
		time.Sleep(drainDelay)
		cancelPublic()
		runErr = <-publicDone
	case runErr = <-publicDone: // listener failed (e.g. port in use)
	case runErr = <-adminDone:
		cancelPublic()
		<-publicDone
	}

	cancelPub()
	if err := <-pubDone; err != nil {
		log.Error("publisher shutdown", "err", err)
	}
	log.Info("event pipeline stopped",
		"published", pub.Stats.Published.Load(),
		"spooled", pub.Stats.Spooled.Load(),
		"dropped", pub.Stats.Dropped.Load(),
		"spool_bytes", pub.SpoolBytes(),
	)

	cancelAdmin()
	select {
	case <-adminDone:
	case <-time.After(time.Second):
	}
	log.Info("tracker stopped")
	return runErr
}
