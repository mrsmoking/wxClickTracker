// Package metrics exposes Prometheus metrics for both binaries.
//
// Counters that the services already keep (publisher.Stats, ingest.Stats) are
// exported through CounterFunc/GaugeFunc that read them at scrape time, so
// there is exactly one source of truth and no double bookkeeping on hot paths.
package metrics

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/mrsmoking/wxClickTracker/internal/enrich"
	"github.com/mrsmoking/wxClickTracker/internal/ingest"
	"github.com/mrsmoking/wxClickTracker/internal/publisher"
	"github.com/mrsmoking/wxClickTracker/internal/tracker"
)

// NewRegistry returns a registry with Go runtime, process and build_info metrics.
func NewRegistry(service, version string) *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name:        "build_info",
			Help:        "Build information; always 1.",
			ConstLabels: prometheus.Labels{"service": service, "version": version},
		}, func() float64 { return 1 }),
	)
	return reg
}

// Handler serves the registry in the Prometheus exposition format.
func Handler(reg *prometheus.Registry) http.Handler {
	return promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg})
}

func counter(reg prometheus.Registerer, name, help string, f func() uint64) {
	reg.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{Name: name, Help: help},
		func() float64 { return float64(f()) }))
}

func gauge(reg prometheus.Registerer, name, help string, f func() float64) {
	reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: name, Help: help}, f))
}

func boolf(f func() bool) func() float64 {
	return func() float64 {
		if f() {
			return 1
		}
		return 0
	}
}

// ---- tracker ---------------------------------------------------------------

// Tracker holds the tracker's request metrics.
type Tracker struct {
	requests *prometheus.CounterVec
	duration prometheus.Histogram
}

// NewTracker registers tracker metrics. pub is read at scrape time.
func NewTracker(reg prometheus.Registerer, pub *publisher.Publisher) *Tracker {
	t := &Tracker{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tracker_requests_total",
			Help: "Requests to /click by outcome.",
		}, []string{"outcome"}),
		duration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "tracker_request_duration_seconds",
			Help: "Time to serve /click, from first byte read to response written.",
			// The hot path is microseconds; anything over 50ms is a problem.
			Buckets: []float64{.0001, .00025, .0005, .001, .0025, .005, .01, .025, .05, .1, .25},
		}),
	}
	reg.MustRegister(t.requests, t.duration)
	// Pre-create series so rate() and alerts work before the first occurrence.
	for _, o := range []tracker.Outcome{
		tracker.OutcomeRedirect, tracker.OutcomeLegacy,
		tracker.OutcomeBadSignature, tracker.OutcomeUnknownKey, tracker.OutcomeMalformed,
		tracker.OutcomeBadVersion, tracker.OutcomeLegacyOff, tracker.OutcomeMethodNotAllowed,
	} {
		t.requests.WithLabelValues(string(o))
	}

	s := &pub.Stats
	counter(reg, "tracker_events_published_total", "Events confirmed by RabbitMQ (live and replayed).", s.Published.Load)
	counter(reg, "tracker_events_replayed_total", "Events published from the disk spool.", s.Replayed.Load)
	counter(reg, "tracker_events_spooled_total", "Events written to the disk spool.", s.Spooled.Load)
	counter(reg, "tracker_events_overflow_total", "Events that found the in-memory buffer full.", s.Overflow.Load)
	counter(reg, "tracker_events_dropped_total", "Events lost: spool full or failing. Must stay 0.", s.Dropped.Load)
	counter(reg, "tracker_publish_errors_total", "Failed publish batches (retried via spool).", s.PublishErrors.Load)
	counter(reg, "tracker_spool_corrupt_lines_total", "Undecodable spool lines skipped on replay.", s.CorruptLines.Load)
	gauge(reg, "tracker_buffer_events", "Events waiting in the in-memory buffer.", func() float64 { return float64(pub.BufferLen()) })
	gauge(reg, "tracker_spool_bytes", "Size of the disk spool.", func() float64 { return float64(pub.SpoolBytes()) })
	gauge(reg, "tracker_broker_connected", "1 if connected to RabbitMQ.", boolf(pub.Connected))
	return t
}

// Observe is the tracker.ClickHandler outcome hook.
func (t *Tracker) Observe(o tracker.Outcome) { t.requests.WithLabelValues(string(o)).Inc() }

// Instrument wraps h with the request duration histogram.
func (t *Tracker) Instrument(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		h.ServeHTTP(w, r)
		t.duration.Observe(time.Since(start).Seconds())
	})
}

// ---- ingester --------------------------------------------------------------

// NewIngester registers ingester metrics and returns hooks to install on the
// consumer. consuming reports whether the consumer is attached to the queue.
func NewIngester(reg prometheus.Registerer, c *ingest.Consumer, consuming func() bool) ingest.Hooks {
	insertDuration := prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "ingester_insert_duration_seconds",
		Help:    "Duration of successful ClickHouse batch inserts.",
		Buckets: prometheus.ExponentialBuckets(0.005, 2, 12), // 5ms … ~10s
	})
	batchRows := prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "ingester_batch_rows",
		Help:    "Rows per ClickHouse insert. Many tiny batches mean low traffic or a too-short flush interval.",
		Buckets: []float64{1, 10, 50, 100, 500, 1000, 2500, 5000, 10000},
	})
	bots := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ingester_bot_clicks_total",
		Help: "Rows classified as bots, by reason.",
	}, []string{"reason"})
	reg.MustRegister(insertDuration, batchRows, bots)
	for _, r := range []string{enrich.BotHead, enrich.BotEmptyUA, enrich.BotScanner, enrich.BotLinkPreview, enrich.BotUA, enrich.BotTooFast} {
		bots.WithLabelValues(r)
	}

	s := &c.Stats
	counter(reg, "ingester_rows_inserted_total", "Rows written to ClickHouse.", s.Inserted.Load)
	counter(reg, "ingester_batches_total", "Successful ClickHouse inserts.", s.Batches.Load)
	counter(reg, "ingester_insert_errors_total", "Failed insert attempts (retried).", s.InsertErrors.Load)
	counter(reg, "ingester_poison_messages_total", "Undecodable messages sent to the DLQ.", s.Poison.Load)
	counter(reg, "ingester_redelivered_total", "Messages RabbitMQ delivered more than once.", s.Redelivered.Load)
	gauge(reg, "ingester_last_insert_timestamp_seconds", "Unix time of the last successful insert.",
		func() float64 { return float64(s.LastInsert.Load()) })
	gauge(reg, "ingester_consuming", "1 if attached to the queue.", boolf(consuming))

	return ingest.Hooks{
		BatchWritten: func(rows int, took time.Duration) {
			insertDuration.Observe(took.Seconds())
			batchRows.Observe(float64(rows))
		},
		Bot: func(reason string) { bots.WithLabelValues(reason).Inc() },
	}
}
