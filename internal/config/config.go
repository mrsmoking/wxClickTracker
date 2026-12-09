package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"
)

// MinKeyBytes is the minimum HMAC secret length (256 bits).
const MinKeyBytes = 32

// Common holds settings shared by both binaries.
type Common struct {
	LogLevel    string // debug | info | warn | error
	MetricsAddr string // address for /metrics, /healthz, /readyz
	AMQPURL     string
	Exchange    string // AMQP exchange click events are published to
	Queue       string // AMQP queue the ingester consumes
}

// Tracker configures the edge redirect service.
type Tracker struct {
	Common

	HTTPAddr        string
	ShutdownTimeout time.Duration

	// HMACKeys maps key id (the `k` link parameter) to its secret.
	HMACKeys      map[string][]byte
	LegacyEnabled bool // accept unsigned v0 links (migration window only)

	TrustedProxies []netip.Prefix // peers allowed to set X-Forwarded-For

	BufferSize     int           // in-memory event buffer capacity
	PublishBatch   int           // events per publisher-confirm round trip
	PublishTimeout time.Duration // per batch
	SpoolDir       string        // directory for the on-disk fallback spool
	SpoolMaxSize   int64         // bytes; events are dropped beyond this

}

// Ingester configures the queue → ClickHouse consumer.
type Ingester struct {
	Common

	ClickHouseDSN   string
	BatchSize       int
	FlushInterval   time.Duration
	ShutdownTimeout time.Duration
}

func loadCommon(e *env, defMetrics string) Common {
	c := Common{
		LogLevel:    strings.ToLower(e.str("LOG_LEVEL", "info")),
		MetricsAddr: e.str("METRICS_ADDR", defMetrics),
		AMQPURL:     e.str("AMQP_URL", "amqp://guest:guest@localhost:5672/"),
		Exchange:    e.str("AMQP_EXCHANGE", "clicks"),
		Queue:       e.str("AMQP_QUEUE", "clicks"),
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		e.fail("LOG_LEVEL", fmt.Errorf("unknown level %q", c.LogLevel))
	}
	return c
}

// LoadTracker reads the tracker configuration from the environment.
func LoadTracker() (Tracker, error) {
	e := &env{}
	c := Tracker{
		Common:          loadCommon(e, ":9090"),
		HTTPAddr:        e.str("TRACKER_HTTP_ADDR", ":8080"),
		ShutdownTimeout: e.duration("TRACKER_SHUTDOWN_TIMEOUT", 15*time.Second),
		LegacyEnabled:   e.bool("TRACKER_LEGACY_ENABLED", false),
		TrustedProxies:  e.prefixes("TRACKER_TRUSTED_PROXIES", "127.0.0.1/32,::1/128,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16"),
		BufferSize:      e.int("TRACKER_BUFFER_SIZE", 50_000, 1),
		PublishBatch:    e.int("TRACKER_PUBLISH_BATCH", 200, 1),
		PublishTimeout:  e.duration("TRACKER_PUBLISH_TIMEOUT", 5*time.Second),
		SpoolDir:        e.str("TRACKER_SPOOL_DIR", "./var/spool"),
		SpoolMaxSize:    int64(e.int("TRACKER_SPOOL_MAX_MB", 1024, 1)) << 20,
	}
	if raw := e.required("TRACKER_HMAC_KEYS"); raw != "" {
		keys, err := ParseHMACKeys(raw)
		if err != nil {
			e.fail("TRACKER_HMAC_KEYS", err)
		}
		c.HMACKeys = keys
	}
	return c, e.err()
}

// LoadIngester reads the ingester configuration from the environment.
func LoadIngester() (Ingester, error) {
	e := &env{}
	c := Ingester{
		Common:          loadCommon(e, ":9091"),
		ClickHouseDSN:   e.str("INGESTER_CLICKHOUSE_DSN", "clickhouse://default:@localhost:9000/default"),
		BatchSize:       e.int("INGESTER_BATCH_SIZE", 5_000, 1),
		FlushInterval:   e.duration("INGESTER_FLUSH_INTERVAL", time.Second),
		ShutdownTimeout: e.duration("INGESTER_SHUTDOWN_TIMEOUT", 30*time.Second),
	}
	return c, e.err()
}

var keyIDRe = regexp.MustCompile(`^[a-z0-9]{1,8}$`)

// ParseHMACKeys parses "id1:base64secret,id2:base64secret".
// Secrets are standard or URL-safe base64, padded or not, and must decode to
// at least MinKeyBytes bytes.
func ParseHMACKeys(raw string) (map[string][]byte, error) {
	keys := map[string][]byte{}
	if strings.TrimSpace(raw) == "" {
		return keys, errors.New("no keys configured")
	}
	for _, pair := range strings.Split(raw, ",") {
		id, secret, ok := strings.Cut(strings.TrimSpace(pair), ":")
		if !ok {
			return nil, fmt.Errorf("entry %q: want id:base64secret", redact(pair))
		}
		if !keyIDRe.MatchString(id) {
			return nil, fmt.Errorf("key id %q: must match %s", id, keyIDRe)
		}
		if _, dup := keys[id]; dup {
			return nil, fmt.Errorf("key id %q: duplicate", id)
		}
		b, err := decodeBase64(secret)
		if err != nil {
			return nil, fmt.Errorf("key %q: secret is not valid base64", id)
		}
		if len(b) < MinKeyBytes {
			return nil, fmt.Errorf("key %q: secret must be >= %d bytes, got %d", id, MinKeyBytes, len(b))
		}
		keys[id] = b
	}
	return keys, nil
}

func decodeBase64(s string) ([]byte, error) {
	s = strings.TrimRight(strings.TrimSpace(s), "=")
	if b, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawURLEncoding.DecodeString(s)
}

// redact keeps config errors from leaking secrets into logs.
func redact(pair string) string {
	if id, _, ok := strings.Cut(pair, ":"); ok {
		return id + ":***"
	}
	if len(pair) > 4 {
		return pair[:4] + "***"
	}
	return "***"
}
