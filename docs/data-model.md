# Data Model

## 1. Event (queue payload)

The edge emits a minimal, **unenriched** event. Everything derivable is computed in the ingester.

```json
{
  "event_id": "0193a6f2-6c1e-7b3a-9c41-2f6d8e0a1b2c",
  "received_at": "2026-12-07T10:00:12.345Z",
  "contract_version": 1,
  "account_id": 1042,
  "contact_id": 99812331,
  "message_id": 5510023,
  "channel": "email",
  "link_generated_at": "2026-12-07T10:00:00Z",
  "target_url": "https://some-business.com/my-awesome-product",
  "method": "GET",
  "ip": "203.0.113.57",
  "user_agent": "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) ...",
  "referer": "",
  "accept_language": "en-US,en;q=0.9"
}
```

- `event_id`: UUIDv7, generated at the edge, used as the idempotency key.
- `ip`: the full client IP **travels only in the queue** (needed for geo). The ingester truncates it before storage. Queue retention is short (consumed within seconds, DLQ TTL 7 days).
- Encoding: JSON. It's easy to debug and the volume is low. Protobuf would be the switch if the volume grows 100x.

## 2. ClickHouse schema

The DDL lives in versioned migrations: [deploy/clickhouse/migrations](../deploy/clickhouse/migrations). Three objects:

| Object | Engine | Purpose |
|---|---|---|
| `clicks` | `ReplacingMergeTree(ingested_at)` | raw clicks, one row per verified request, bots included and flagged |
| `clicks_daily` | `AggregatingMergeTree` | per (account, day, message, channel, is_bot): click count + unique-contact state |
| `clicks_daily_mv` | materialized view | fills `clicks_daily` on every insert into `clicks` |

**Why this layout**
- **Dedup:** `ReplacingMergeTree` with `event_id` in the sorting key. Redeliveries (at-least-once) collapse during merges. Exact counts: `FINAL` or `uniqExact(event_id)`. Duplicates always land in the same partition (same `received_at`), so merges can see them.
- **Sorting key `(account_id, toDate(received_at), message_id, event_id)`** fits the access pattern: every query is scoped to one account, then a date range and/or a message. Benchmark: an account + 7-day query reads 2 of 1,233 granules.
- **Skip index `bloom_filter` on `contact_id`** for "all clicks of contact X" (timeline, GDPR export/erasure) when the account is unknown: skips ~86% of granules.
- **Monthly partitions + TTL:** raw clicks are kept for 25 months (year-over-year comparison), aggregates for 5 years. TTL drops whole parts, so it's cheap.
- **Codecs:** `Delta + ZSTD` on timestamps, `ZSTD(3)` on long text (URL, UA, referer), `LowCardinality` on enum-like columns.
- **`seconds_to_click` is an `ALIAS` column:** it's computed from `received_at - link_generated_at` at read time, not stored. This saves ~4 bytes per row, and the value can never disagree with its inputs.
- **`ip_trunc` is `IPv6`:** IPv4 is stored as `::ffff:a.b.c.0`. One column type covers both families.

**Caveat on `clicks_daily`:** the MV sees rows *before* deduplication, so `clicks` can be slightly overcounted after broker redeliveries (rare, and visible in metrics). `unique_contacts` isn't affected. Billing-grade numbers come from the raw table with `FINAL`.

## 3. Migrations

[golang-migrate](https://github.com/golang-migrate/migrate) via its official Docker image, with no Go code involved. In docker compose the `migrate` service runs once before the ingester starts (`service_completed_successfully`). In production the same image runs as a CI/CD step or a Kubernetes Job before rollout.

```bash
make migrate                         # apply pending migrations
make migrate-down                    # roll back the last one
make migration NAME=add_utm_columns  # scaffold NNNNNN_add_utm_columns.{up,down}.sql
```

Rules: migrations are append-only once released. Statements are split on `;` (`x-multi-statement`), so a comment must never contain one. Destructive changes (column type changes on large tables) go through a new table + backfill, not `ALTER ... MODIFY` in place.

## 4. Example queries

```sql
-- Campaign report: total / human / unique human clicks per message
SELECT message_id,
       sum(cnt)              AS total,
       sumIf(cnt, is_bot = 0) AS human,
       sumIf(uniq, is_bot = 0) AS unique_human
FROM
(
    SELECT message_id, is_bot,
           countMerge(clicks)         AS cnt,
           uniqMerge(unique_contacts) AS uniq
    FROM clicks_daily
    WHERE account_id = 1042 AND day >= today() - 30
    GROUP BY message_id, is_bot
)
GROUP BY message_id;

-- Time-to-click distribution (humans)
SELECT quantiles(0.5, 0.9, 0.99)(seconds_to_click)
FROM clicks WHERE account_id = 1042 AND message_id = 5510023 AND is_bot = 0;

-- Device split
SELECT device_type, count() FROM clicks
WHERE account_id = 1042 AND received_at >= now() - INTERVAL 7 DAY AND is_bot = 0
GROUP BY device_type;
```

## 5. Benchmark (10M synthetic clicks)

Local Docker (Apple Silicon laptop, ClickHouse 25.8). Distribution is skewed like real traffic: 2,000 accounts, the largest one with 793K clicks; 200K contacts; 30 days. Script: generated with `numbers()` + `cityHash64`, UUIDv7 ids as produced by the tracker.

| Metric | Value |
|---|---|
| Insert 10M rows (single `INSERT … SELECT`) | 28 s |
| Size on disk | 390 MiB (2.77 GiB uncompressed, **7.3×**) |
| Bytes per row | **~41 B** → 200–400M clicks/year ≈ **8–16 GiB/year** |
| Largest column | `event_id` 106 MiB (UUIDs are near-incompressible: the price of idempotency) |

| Query (second run) | Time | Rows read |
|---|---|---|
| Campaign report, largest account, 30 days (raw table, `uniqExact`) | 40 ms | 0.8M (8%) |
| Device split, largest account, 7 days | 18 ms | 221K (2.2%) |
| Time-to-click quantiles for one message | 7 ms | 655K |
| Small account, all messages | 2 ms | 16K (0.2%) |
| Contact timeline within an account | 12 ms | 33K (0.3%) |
| Contact across all accounts (bloom filter) | 8 ms | 1.4M (14%) |
| Full scan, group by target host | 10 ms | 10M (100%) |

Conclusion: at the expected volume one ClickHouse node has orders of magnitude of headroom. Dashboards can read raw data directly; `clicks_daily` is there for the dashboard that loads 50 widgets at once, not because raw queries are slow.
