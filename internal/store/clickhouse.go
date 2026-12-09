// Package store writes enriched click rows to ClickHouse.
package store

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/mrsmoking/wxClickTracker/internal/enrich"
)

// columns must match the INSERT order in Write. seconds_to_click is an ALIAS
// column computed by ClickHouse, so it is not inserted.
const insertSQL = `INSERT INTO clicks (
	event_id, received_at, contract_version,
	account_id, contact_id, message_id, channel, link_generated_at,
	target_url, target_host, target_path,
	method, ip_trunc, country, user_agent, device_type, os, browser, referer, accept_language,
	is_bot, bot_reason
)`

// ClickHouse is a batch writer over the native protocol.
type ClickHouse struct {
	conn driver.Conn
}

// Open connects using a DSN such as
// clickhouse://user:pass@host:9000/tracking?dial_timeout=5s
func Open(ctx context.Context, dsn string) (*ClickHouse, error) {
	opts, err := clickhouse.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("clickhouse dsn: %w", err)
	}
	if opts.DialTimeout == 0 {
		opts.DialTimeout = 5 * time.Second
	}
	opts.Compression = &clickhouse.Compression{Method: clickhouse.CompressionLZ4}
	opts.ClientInfo.Products = append(opts.ClientInfo.Products, struct{ Name, Version string }{"wx-ingester", "1"})
	conn, err := clickhouse.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("clickhouse open: %w", err)
	}
	pctx, cancel := context.WithTimeout(ctx, opts.DialTimeout)
	defer cancel()
	if err := conn.Ping(pctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("clickhouse ping: %w", err)
	}
	return &ClickHouse{conn: conn}, nil
}

// Write inserts rows as one block. One block = one part on the server, which
// is why the ingester batches: thousands of rows per insert, about once a second.
func (c *ClickHouse) Write(ctx context.Context, rows []enrich.Row) error {
	if len(rows) == 0 {
		return nil
	}
	batch, err := c.conn.PrepareBatch(ctx, insertSQL)
	if err != nil {
		return fmt.Errorf("prepare batch: %w", err)
	}
	for i := range rows {
		r := &rows[i]
		if err := batch.Append(
			r.EventID, r.ReceivedAt, r.ContractVersion,
			r.AccountID, r.ContactID, r.MessageID, r.Channel, r.LinkGeneratedAt,
			r.TargetURL, r.TargetHost, r.TargetPath,
			r.Method, ipv6(r), r.Country, r.UserAgent, r.DeviceType, r.OS, r.Browser, r.Referer, r.AcceptLanguage,
			r.IsBot, r.BotReason,
		); err != nil {
			_ = batch.Abort()
			return fmt.Errorf("append row %s: %w", r.EventID, err)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("send batch: %w", err)
	}
	return nil
}

// ipv6 maps the stored address to the IPv6 column (IPv4 as ::ffff:a.b.c.d).
func ipv6(r *enrich.Row) net.IP {
	if !r.IPTrunc.IsValid() {
		return net.IPv6zero
	}
	b := r.IPTrunc.As16()
	return net.IP(b[:])
}

// Ping checks connectivity (for readiness).
func (c *ClickHouse) Ping(ctx context.Context) error { return c.conn.Ping(ctx) }

// Close closes the connection pool.
func (c *ClickHouse) Close() error { return c.conn.Close() }
