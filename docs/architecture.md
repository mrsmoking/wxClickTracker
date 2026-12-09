# Architecture & Decisions

## 1. Load profile (assumptions)

| Metric | Value | Notes |
|---|---|---|
| Messages / day | 10M | given |
| Human clicks / day | 300–500K | 3–5% click rate |
| Scanner / prefetch hits | +50–200% on top | corporate mail gateways (Safe Links, Mimecast, Proofpoint) open every link |
| Average RPS | ~5–15 | |
| Peak RPS | ~500 | most clicks land within hours of a send; big campaigns stack |
| **Design target** | **2,000 RPS per instance, p99 < 20 ms** | ~4x headroom over the peak on one node; 2+ nodes for HA. Measured: p99 0.63 ms at 2,000 RPS ([testing.md](testing.md)) |
| Rows / year | ~200–400M | trivial for ClickHouse: ~8–16 GiB compressed (measured, [data-model.md §5](data-model.md#5-benchmark-10m-synthetic-clicks)) |

Conclusion: raw throughput is not the hard part. The hard parts are **correctness of the redirect**, **never losing or blocking a click**, **security of the link**, and **clean analytics data** (bots vs humans).

## 2. Guiding principles

1. **The redirect is the product.** The contact must land on the target page whatever happens to storage. The hot path does no network I/O.
2. **Analytics is best-effort-but-durable.** At-least-once delivery from the edge to storage, idempotent writes in storage.
3. **Never become an open redirect.** Only signed links are redirected.
4. **Store raw facts, aggregate at query time.** Uniqueness, bot filtering and attribution are query-time decisions, so the rules can change without migrations.
5. **Boring, observable, small.** Two stateless Go binaries, one queue, one analytical DB.

## 3. Components

```
                         ┌───────────────────────────── tracker (Go, stateless, N replicas) ───────────────┐
 contact ── HTTPS ─▶ HAProxy ─▶ GET /click ─▶ parse ─▶ verify HMAC ─▶ 302 Location: target                  │
                         │                              │                                                   │
                         │                              └─▶ build ClickEvent ─▶ bounded in-mem buffer        │
                         │                                                        │                         │
                         │                                         publisher (confirms) ─▶ RabbitMQ         │
                         │                                                        │ broker down / full     │
                         │                                                        └─▶ local disk spool ─┐   │
                         │                                                             replay later  ◀──┘   │
                         └──────────────────────────────────────────────────────────────────────────────────┘

 RabbitMQ  (quorum queue `clicks`, delivery limit 5, dead-letters via `clicks.dlx` to `clicks.dlq`)
     │
     ▼
 ingester (Go, N replicas) ─▶ enrich (UA parse, bot detection, geo*) ─▶ batch (5k rows or 1s) ─▶ ClickHouse
                                                                          ack after successful INSERT

 ClickHouse: clicks (ReplacingMergeTree, raw)  ──MV──▶  clicks_daily (AggregatingMergeTree, dashboards)
```
`*` GeoIP is a stub interface in the MVP (MaxMind GeoLite2 plugs in).

### 3.1 `tracker` (edge HTTP service)
- `GET /click` and `HEAD /click`: validate, redirect, emit an event. `HEAD` and known prefetch patterns still get a 302 (we must not break scanners, or mail gets flagged), but are marked as non-human.
- Response: `302 Found`, `Cache-Control: no-store, private`, `X-Robots-Tag: noindex`, no body. No `Referrer-Policy` override: the target may rely on the referrer, so the browser default stays. **Not 301**: browsers cache 301, and repeat clicks would never reach us.
- Invalid or unsigned link: `400` with a small neutral HTML page. **No redirect.**
- Event emission is a non-blocking `select` on a bounded channel. If the channel is full, the event goes to the disk spool. If the spool is also unavailable, the event is dropped and counted in a metric. The redirect is never delayed.
- Publisher: a persistent AMQP connection with publisher confirms and batched publishes. On broker outage, events go to an append-only JSONL spool; a replayer drains it when the broker is back.
- Graceful shutdown: stop accepting requests, drain the buffer to the broker (or the spool), then exit.

### 3.2 `ingester` (queue → ClickHouse)
- Consumes with `prefetch = batch size`. Flushes a batch on size (5,000) or time (1 s). Acks the whole batch only after ClickHouse confirms the INSERT (at-least-once).
- Enrichment happens here, not at the edge, to keep the edge fast and to re-enrich in the future if the rules change: UA → device/OS/browser, bot classification, geo, target host extraction.
- **OS and browser** come from [ua-parser/uap-go](https://github.com/ua-parser/uap-go), the Go port of uap-core: the shared User-Agent regex database also used by Elasticsearch, Logstash and Snowplow. It recognises in-app browsers (Facebook, Instagram, Google app) and the WebViews of mail apps, a large share of email and SMS clicks. Names are stored as uap-core reports them (`Mobile Safari`, `Chrome Mobile`, `Mac OS X`); grouping happens in report queries. uap-core has no device category, so `device_type` (mobile, tablet, desktop) comes from a few well-known tokens. Lookups are cached (warm: ~0.6 µs per event).
- Poison messages (undecodable, wrong type or schema, invalid `event_id`) are rejected **immediately** to the DLQ, so they never block a batch. Messages that keep failing for other reasons (e.g. a consumer crash mid-batch) are dead-lettered by the quorum queue after 5 deliveries.
- If ClickHouse is down, the ingester stops acking. Messages accumulate in RabbitMQ, which is exactly what the queue is for. Retries use exponential backoff.

### 3.3 Why a queue at all, and not a direct batch insert from the edge?
ClickHouse could take the inserts directly with async inserts. A queue is still worth it because:
- it decouples the edge from DB maintenance windows and outages (hours of buffering instead of seconds);
- enrichment and bot rules evolve and deploy separately from the redirect path;
- other consumers (webhooks to customers, real-time automations such as "contact clicked → send follow-up") can subscribe to the same exchange later.

## 4. Technology choices

| Choice | Why | Rejected alternatives |
|---|---|---|
| **Go 1.27** (stdlib `net/http`) | A tiny hot path with low latency, a single static binary and cheap concurrency for the async publisher. | PHP/Symfony: the request-per-process model makes a non-blocking fire-and-forget buffer awkward, and the per-request bootstrap cost is pointless for a 302. |
| **RabbitMQ** (quorum queue) | In the preferred stack, durable, publisher confirms, DLX. The volume (~1M msgs/day) is far below its limits. | Kafka: better for replay, but operationally heavier than this volume needs. |
| **ClickHouse** | Append-only event data with time-range plus account-filtered aggregations. 10–20x compression, materialized views. | MySQL: wrong shape for analytics at hundreds of millions of rows. Elastic: costlier storage, weaker aggregations. |
| **Redis** | Not used in the MVP. Planned for short links (SMS) and shared per-IP limit state across replicas. | |
| **Docker / docker-compose** | Local env and the CI image. Prod: the same image under k8s or systemd. | |

## 5. Data semantics

- **Delivery:** at-least-once from the edge to ClickHouse. Each event gets an `event_id` (UUIDv7, time-ordered) **at the edge**, so redeliveries carry the same id and `ReplacingMergeTree` collapses them.
- **A click is a raw fact.** Repeated clicks by the same contact are stored. "Unique clicks" = `uniqExact(contact_id)` per message at query time.
- **Bots are flagged, not dropped** (`is_bot`, `bot_reason`). Dashboards filter by default; data scientists can still see everything.
- **Bot heuristics (v1)**, first match wins, stored as `bot_reason`:
  1. `head`: `HEAD` request (link checkers, gateways);
  2. `ua_empty`: no User-Agent;
  3. `ua_scanner`: email security gateways (Mimecast, Proofpoint, Barracuda, ...), a short domain-specific list, because generic crawler lists don't cover them;
  4. `link_preview`: messenger/social unfurlers (WhatsApp, Slack, Telegram, Facebook), kept as a separate category;
  5. `ua_bot`: known crawlers, HTTP libraries and headless browsers via [monperrus/crawler-user-agents](https://github.com/monperrus/crawler-user-agents), the most widely used open crawler pattern list (~1.5k patterns, updated continuously). Updating the rules = bumping the module version;
  6. `too_fast`: click less than 5 s after the link was generated (`t` in the contract).

  v2: bursts of many different contacts from one IP within seconds (gateway pattern, flagged by an offline job), and known scanner IP ranges.

## 6. Security & privacy

- **HMAC-SHA256 signature** over all link parameters closes the open redirect and parameter tampering (for example, attributing clicks to another account). Keys are versioned (`k=`) for rotation. See [contract.md](contract.md).
- Target scheme allowlist: `http`, `https` only (no `javascript:`, `data:`).
- **IP handling (GDPR):** the raw IP is never stored. We store a truncated IP (IPv4 /24, IPv6 /48) for geo and bot analysis. Geo is resolved from the full IP in memory, before truncation.
- `contact_id` is an opaque platform id, not PII by itself. It is signed, so it cannot be enumerated or forged.
- **No per-IP limit on click recording in the MVP.** A flood from one IP is redirected and recorded, and non-browser clients are still flagged as bots. The planned design (README, two more weeks) limits only *recording*, never the redirect, because hundreds of real people can share one IP (office NAT, mobile CGNAT).
- **Volumetric DDoS protection is out of scope for the MVP.** It belongs in HAProxy (see README, two more weeks).
- Bounded input everywhere: request headers including the URL are capped at 16 KB, target URLs at 4 KB, header fields copied into events are clipped (UA 512 B, referer 1 KB). Strict server timeouts (slowloris). Duplicate query parameters are rejected (parameter pollution).

## 7. Observability

- **Metrics:** Prometheus `/metrics` on the admin port of each binary (tracker `:9090`, ingester `:9091`). Counters the services already keep are exported at scrape time, so there is no double bookkeeping on the hot path.

  | Tracker | Ingester |
  |---|---|
  | `tracker_requests_total{outcome}`: redirect, legacy_redirect, bad_signature, unknown_key, malformed, … | `ingester_rows_inserted_total`, `ingester_batches_total` |
  | `tracker_request_duration_seconds` (histogram, 100µs…250ms) | `ingester_insert_duration_seconds`, `ingester_batch_rows` (histograms) |
  | `tracker_events_{published,replayed,spooled,overflow,dropped}_total` | `ingester_insert_errors_total`, `ingester_poison_messages_total`, `ingester_redelivered_total` |
  | `tracker_buffer_events`, `tracker_spool_bytes`, `tracker_broker_connected` | `ingester_bot_clicks_total{reason}` |
  | `tracker_publish_errors_total`, `tracker_spool_corrupt_lines_total` | `ingester_consuming`, `ingester_last_insert_timestamp_seconds` |

  Both binaries also export `build_info{service,version}`, Go runtime and process metrics. RabbitMQ queue depth comes from its `rabbitmq_prometheus` plugin (`:15692`, enabled in compose).
- **Logs:** structured JSON (`log/slog`). There is no per-click access log, since HAProxy already has one. Rejected links are logged at debug level only (metrics carry the rate). Repeated warnings are throttled **per message** (once per 10 s, with a `suppressed` count), so a long outage doesn't flood logs and one problem never hides another.
- **Health:** `/healthz` (process is alive), `/readyz` (ready for traffic). Broker state does **not** affect tracker readiness, because redirects must keep working without it. On SIGTERM `/readyz` flips to 503 first, then the listener closes 3 s later.
- **Alerts:** [deploy/prometheus/alerts.yml](../deploy/prometheus/alerts.yml), 13 rules validated with `promtool` (`make check-alerts`). Critical: instance down, events dropped, ClickHouse inserts failing, ingester not consuming. Warning: p99 > 50 ms, broker disconnected, spool not draining, bad-signature spike (key mismatch or open-redirect probing), queue backlog, DLQ not empty. Info: legacy links still clicked.

## 8. Configuration & deployment

- 12-factor: everything through env variables (`TRACKER_*`, `INGESTER_*`), documented in `.env.example`. HMAC keys come from a secret store (env/file mount), never from the repo.
- One Docker image per binary (distroless, non-root, ~12 MB). `docker-compose.yml` brings up the full stack locally, including a one-shot `migrate` job (golang-migrate).
- GitLab CI: lint + govulncheck → unit, integration (testcontainers) and migration tests → images → manual migrate/deploy. See [README › CI/CD](../README.md#cicd).
- Prod topology: ≥2 tracker replicas behind HAProxy, ≥2 ingesters, a 3-node RabbitMQ cluster (quorum queues), ClickHouse with a replica.

## 9. Assumptions

1. `accountId`, `contactId` and `messageId` are unsigned 64-bit integers on the platform.
2. The link transformer and the tracker can share a secret (the HMAC key set) through the platform's secret storage.
3. HAProxy terminates TLS and passes the client IP in `X-Forwarded-For`. We trust only the configured proxy CIDRs.
4. Targets are arbitrary customer URLs. We do not maintain a per-account domain allowlist in the MVP (the signature makes that unnecessary for security).
5. Analytics consumers read from ClickHouse directly or through a separate reporting API. A stats API is out of scope for the MVP.
6. Up to a few seconds of analytics delay is acceptable. Redirect latency is not.
