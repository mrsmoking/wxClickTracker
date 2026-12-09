//go:build integration

// Package integration runs the real pipeline against real RabbitMQ and
// ClickHouse started by testcontainers-go:
//
//	HTTP /click → tracker handler → publisher → RabbitMQ → ingest consumer → ClickHouse
//
// Run with: make test-integration   (needs a Docker daemon)
package integration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/testcontainers/testcontainers-go"
	tcclickhouse "github.com/testcontainers/testcontainers-go/modules/clickhouse"
	tcrabbit "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
)

// Same images as docker-compose.yml.
const (
	rabbitImage     = "rabbitmq:4.1-management-alpine"
	clickhouseImage = "clickhouse/clickhouse-server:25.8"
)

var (
	amqpURL string
	chDSN   string
	chConn  driver.Conn
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	rmq, err := tcrabbit.Run(ctx, rabbitImage,
		tcrabbit.WithAdminUsername("test"), tcrabbit.WithAdminPassword("test"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "start rabbitmq:", err)
		return 1
	}
	defer func() { _ = testcontainers.TerminateContainer(rmq) }()
	if amqpURL, err = rmq.AmqpURL(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	ch, err := tcclickhouse.Run(ctx, clickhouseImage,
		tcclickhouse.WithDatabase("tracking"),
		tcclickhouse.WithUsername("test"),
		tcclickhouse.WithPassword("test"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "start clickhouse:", err)
		return 1
	}
	defer func() { _ = testcontainers.TerminateContainer(ch) }()
	if chDSN, err = ch.ConnectionString(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	opts, err := clickhouse.ParseDSN(chDSN)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if chConn, err = clickhouse.Open(opts); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = chConn.Close() }()

	if err := applyMigrations(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "migrations:", err)
		return 1
	}
	return m.Run()
}

// applyMigrations runs the production *.up.sql files the way golang-migrate
// does with x-multi-statement: split on ';' and execute in order.
func applyMigrations(ctx context.Context) error {
	files, err := filepath.Glob(filepath.Join("..", "..", "deploy", "clickhouse", "migrations", "*.up.sql"))
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return errors.New("no migrations found")
	}
	sort.Strings(files)
	for _, f := range files {
		raw, err := os.ReadFile(f) // #nosec G304 -- repository file
		if err != nil {
			return err
		}
		for _, stmt := range strings.Split(string(raw), ";") {
			if strings.TrimSpace(stripComments(stmt)) == "" {
				continue
			}
			if err := chConn.Exec(ctx, stmt); err != nil {
				return fmt.Errorf("%s: %w", filepath.Base(f), err)
			}
		}
	}
	return nil
}

func stripComments(s string) string {
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// eventually polls cond until it returns true or the deadline passes.
func eventually(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, what)
}

func queryUint(t *testing.T, q string, args ...any) uint64 {
	t.Helper()
	var n uint64
	if err := chConn.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}
