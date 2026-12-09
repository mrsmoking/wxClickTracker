# wxClickTracker

Click tracking for `tracking.saas-example.com`. The service verifies a signed tracking link, redirects the contact to the target page, and reliably delivers the click to ClickHouse for marketing analytics.

```
contact ─▶ HAProxy ─▶ tracker ── verify HMAC ─▶ 302 to target            (no I/O on this path)
                         └─ async ─▶ RabbitMQ ─▶ ingester ── enrich, batch ─▶ ClickHouse
                            (disk spool if the broker is down)
```

**At a glance**
- **Fast redirect:** p99 **0.63 ms** at **2,000 req/s** on a laptop. Every one of 153,499 redirects reached ClickHouse: no loss, no duplicates.
- **The redirect never depends on storage.** RabbitMQ, the ingester or ClickHouse can be down: contacts are still redirected and clicks are delivered later.
- **The proposed link contract is signed (HMAC).** The current one is an open redirect. See [Link contract changes](#link-contract-changes).
- **Bots and mail scanners are flagged, not dropped.** Device, OS, browser and time-to-click are stored. IPs are anonymised.
- **Ships with** Prometheus metrics, 13 alert rules, ClickHouse migrations, unit/integration/load tests and a GitLab pipeline.

Stack: Go 1.27, RabbitMQ 4.1 (quorum queues), ClickHouse 25.8, Docker. Estimate given: MVP in 3 working days (deadline 2026-12-09).

---

## Contents

1. [How to run](#how-to-run)
2. [Decisions and why](#decisions-and-why)
3. [Assumptions](#assumptions)
4. [Link contract changes](#link-contract-changes)
5. [Failure modes](#failure-modes)
6. [Configuration](#configuration)
7. [Testing](#testing)
8. [CI/CD](#cicd)
9. [Project layout](#project-layout)
10. [What I'd do with two more weeks](#what-id-do-with-two-more-weeks)

Deep dives: [architecture](docs/architecture.md) · [link contract](docs/contract.md) · [data model and ClickHouse benchmark](docs/data-model.md) · [testing and load test](docs/testing.md)

---

## How to run

Requirements: Docker with Compose v2 and `make`. Go is only needed for tests and the `make link` helper. Any Go version works: the `toolchain` line in `go.mod` downloads Go 1.27.4 automatically.

```bash
make up        # build images; start tracker, ingester, RabbitMQ, ClickHouse; apply migrations
```

Then click a link and see where it went:

```bash
# A signed link, as if the email went out an hour ago (-t = link generation time)
LINK=$(make -s link URL='https://some-business.com/my-awesome-product' ARGS="-a 1042 -c 99812331 -m 5510023 -t $(( $(date +%s) - 3600 ))")
echo "$LINK"

curl -i "$LINK"                                      # 302 Found → https://some-business.com/my-awesome-product
curl -s -o /dev/null -w '%{http_code}\n' "$LINK" \
  -A 'Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1'
curl -i "$(echo "$LINK" | sed 's/a=1042/a=1043/')"   # tampered link → 400, no redirect

make clicks    # two rows: the iPhone click (mobile / iOS / Mobile Safari, ~3600 s to click) and curl, flagged is_bot=1 (ua_bot)
```

`make link` wraps [cmd/linkgen](cmd/linkgen), a CLI that signs links with the dev key. It uses the same code the link transformer can reuse.

```bash
make logs      # tracker + ingester logs (JSON)
make down      # stop; `make clean-data` also deletes volumes
make help      # all targets
```

| What | Where |
|---|---|
| Click endpoint | http://localhost:8080/click |
| Tracker health / metrics | http://localhost:9090/readyz · `/healthz` · `/metrics` |
| Ingester health / metrics | http://localhost:9091/readyz · `/healthz` · `/metrics` |
| RabbitMQ UI | http://localhost:15672 (tracker / tracker) |
| ClickHouse HTTP | http://localhost:8123 (tracker / tracker, database `tracking`) |

Port taken? Override it: `TRACKER_PORT=18080 make up` (the same for `make link`).

---

## Decisions and why

Details and rejected alternatives: [docs/architecture.md](docs/architecture.md).

| # | Decision | Why |
|---|---|---|
| 1 | **Go** for both services | The hot path is tiny and latency-critical. A fire-and-forget buffer needs a long-lived process with cheap concurrency, which a request-per-process PHP model doesn't give. One static binary per service, 12 MB distroless images. |
| 2 | **Redirect first, events asynchronously.** Bounded in-memory buffer → RabbitMQ with publisher confirms → **disk spool** when the broker is down or the buffer is full | The redirect is the product. Storage problems must never block or fail it. The spool turns a broker outage into a delay instead of data loss. |
| 3 | **RabbitMQ between tracker and ClickHouse** (quorum queue, DLQ, delivery limit) | Absorbs hours of ClickHouse downtime. Enrichment can be deployed separately from the edge. Other consumers (webhooks, automations) can subscribe later. Kafka would also work, but it's heavier than ~1M msgs/day needs. |
| 4 | **At-least-once + idempotent storage.** `event_id` (UUIDv7) is generated at the edge, `ReplacingMergeTree` collapses duplicates | Exactly-once across a queue is expensive. Dedup by key is cheap. Integration tests prove both paths: same batch and separate batches. |
| 5 | **Enrichment in the ingester, not at the edge** | The tracker stays trivial. Bot rules and UA parsing evolve without touching the redirect path, and data can be re-enriched. OS and browser come from [ua-parser/uap-go](https://github.com/ua-parser/uap-go) (uap-core, the shared regex database behind Elasticsearch and Snowplow): unlike lighter parsers, it recognises in-app browsers and mail-app WebViews, a large share of email and SMS clicks. |
| 6 | **ClickHouse, raw facts + one daily aggregate** | Click data is append-only, filtered by account and time. Benchmark: 10M rows → 390 MiB, ~41 B/row (8–16 GiB/year), the heaviest dashboard query takes 40 ms. Uniqueness and bot filtering happen at query time, so rules can change without migrations. |
| 7 | **Bots flagged, not dropped** (`is_bot`, `bot_reason`): HEAD, empty UA, email security scanners, link previews, known crawlers ([monperrus/crawler-user-agents](https://github.com/monperrus/crawler-user-agents)), click < 5 s after send | Corporate mail gateways "click" every link and inflate CTR. Flags keep reports honest without losing data. |
| 8 | **Privacy by default** | The raw IP is never stored (truncated to /24 and /48). Geo is resolved from the full IP in memory. Spool files are `0600`. |
| 9 | **Operable from day one** | `/healthz` + `/readyz` with drain on SIGTERM, graceful flush of buffered events, Prometheus metrics, 13 alert rules, JSON logs with per-message throttling, versioned migrations (golang-migrate). |

What "production grade" means here, concretely: no lost clicks under any single-component failure (see [Failure modes](#failure-modes)), no open redirect, bounded memory and disk everywhere, every failure observable and alertable, reproducible builds and migrations, and tests proving the above against real RabbitMQ and ClickHouse.

---

## Assumptions

1. **IDs** (`accountId`, `contactId`, `messageId`) are unsigned 64-bit integers. If they turn out to be UUIDs, only column types change.
2. The link transformer and the tracker **share the HMAC key set** through the platform's secret storage.
3. **HAProxy terminates TLS** and appends the client IP to `X-Forwarded-For`. Only configured proxy CIDRs are trusted.
4. **Targets are arbitrary customer URLs** (http/https). No per-account domain allowlist: the signature makes it unnecessary.
5. **Analytics is read from ClickHouse** (dashboards, analysts, a future reporting API). A customer-facing stats API is out of scope.
6. **A few seconds of analytics delay is fine. Redirect latency is not.**
7. Volume per the brief: 10M messages/day, 3–5% CTR, bursty. The design target is 2,000 req/s per instance (4× the estimated peak). Gateway scanners may add +50–200% non-human hits.
8. **Volumetric DDoS protection** belongs in HAProxy / the edge network, not in this service (see two more weeks).
9. **No per-IP limit on click recording in the MVP.** Floods are bounded by HAProxy in production. Click fraud protection is planned (see two more weeks).

---

## Link contract changes

Full proposal with signature spec, test vectors and open questions: [docs/contract.md](docs/contract.md).

**Today (v0)**
```
https://tracking.saas-example.com/click?account={accountId}&contact={contactId}&link={base64encodedTargetLink}
```

**Proposed (v1)**
```
https://tracking.saas-example.com/click?v=1&k={keyId}&a={accountId}&c={contactId}&m={messageId}&ch={channel}&t={generatedAt}&u={base64urlTarget}&s={signature}
```

| Change | Why |
|---|---|
| **`s`: HMAC-SHA256 signature** (128-bit, 22 chars) over all values in a fixed order | v0 is an **open redirect**: anyone can wrap a phishing URL in our domain. That gets the domain blocklisted and hurts deliverability for *every* customer. It also stops forged clicks (changing `account`/`contact`). |
| **`k`: key id** | Key rotation without breaking links already sitting in inboxes. |
| **`m`: message id** | Without it, clicks can't be attributed to a message or campaign, which is the main analytics question. |
| **`ch`: channel** (`e`/`s`/`p`/`w`/`o`) | Email vs SMS vs push performance. |
| **`t`: link generation time** | Time-to-click metric and detection of scanners that "click" seconds after delivery. |
| **`u`: base64url without padding** instead of standard base64 | `+`, `/`, `=` break in query strings (a `+` decodes as a space). |
| **`v`: version** | Future changes stop being breaking changes. |
| Short parameter names | Shorter links: SMS segments cost money. |

**Migration.** v0 links already sent stay clickable behind `TRACKER_LEGACY_ENABLED=true` during an agreed window. It is logged as a warning, counted in metrics and alerted on, because it is an open redirect while enabled. After the window, v0 links get the neutral 400 page.

**For the other developer.** `internal/link` (`Sign`, `BuildURL`, `Verifier.Parse`) can be imported directly, or ported. `internal/link/testdata/vectors.json` has inputs, canonical strings and expected signatures. The k6 load test signs links in JavaScript from the spec alone, and the Go tracker accepts them. That doubles as a cross-language check.

**Open questions for the transformer:** is `m` per recipient or per campaign (per recipient preferred)? Are ids numeric? Do we need a link id within a message (`l=`)? Who appends UTM parameters (proposal: the transformer; the tracker never rewrites the target)?

**What v1 does not hide.** The signature stops anyone from *changing* the ids in a link, but not from *reading* them: `a`, `c` and `m` are plain numbers in the URL. Whoever sees a forwarded link learns our internal ids, but can't use them to build another valid link. A conscious MVP trade-off. The fix for v2 is to encrypt these values into one opaque parameter: same link length, still no database on the click path ([contract.md §2.3](docs/contract.md)).

**Later (v2, SMS):** short links `https://trk.saas-example.com/{token}` resolved from a KV store ([contract.md §4](docs/contract.md)).

---

## Failure modes

Each row except the hard crash was exercised with the real stack: tests, live outage drills or the load test.

| Failure | Contact | Click data |
|---|---|---|
| RabbitMQ down | redirected | spooled to disk, replayed when the broker returns (`tracker_events_replayed_total`) |
| Ingester or ClickHouse down | redirected | held in RabbitMQ unacked, inserted on recovery. Nothing acked before insert |
| Tracker stopped (SIGTERM, rolling deploy) | `/readyz` → 503, HAProxy drains for 3 s, in-flight requests finish | buffer flushed to the broker, or spooled |
| Tracker hard crash (SIGKILL / OOM) | other replicas serve | spool survives; events still in the in-memory buffer (normally milliseconds of traffic) are lost |
| Broker down **and** spool full (1 GiB default) | redirected | dropped and counted. `TrackerEventsDropped` is a critical alert |
| Duplicate delivery | — | collapsed by `event_id` (`FINAL` / `uniqExact`) |
| Undecodable message | — | straight to `clicks.dlq`, the rest of the batch is unaffected |
| Tampered or unsigned link | 400 neutral page, no redirect | not recorded, `bad_signature` metric and alert on spikes |
| Flood or click fraud from one IP | redirected | recorded. There is no per-IP limit in the MVP (planned, see two more weeks). Non-browser clients are still flagged as bots |

---

## Configuration

12-factor: everything is set through environment variables. Invalid configuration stops startup with **all** problems listed at once, and secret values are never echoed. A ready-to-copy file: [.env.example](.env.example).

| Variable | Default | Meaning |
|---|---|---|
| **Common** | | |
| `LOG_LEVEL` | `info` | `debug` \| `info` \| `warn` \| `error` |
| `METRICS_ADDR` | `:9090` tracker, `:9091` ingester | admin port: `/healthz`, `/readyz`, `/metrics` |
| `AMQP_URL` | `amqp://guest:guest@localhost:5672/` | RabbitMQ |
| `AMQP_EXCHANGE`, `AMQP_QUEUE` | `clicks`, `clicks` | topology; DLX/DLQ derive from them (`clicks.dlx`, `clicks.dlq`) |
| **Tracker** | | |
| `TRACKER_HMAC_KEYS` | — (**required**) | `id:base64secret[,id2:…]`, secrets ≥ 32 bytes. All listed keys verify; links are signed by the transformer |
| `TRACKER_HTTP_ADDR` | `:8080` | public listener |
| `TRACKER_LEGACY_ENABLED` | `false` | accept unsigned v0 links (migration window only) |
| `TRACKER_TRUSTED_PROXIES` | loopback + RFC 1918 | CIDRs allowed to set `X-Forwarded-For` |
| `TRACKER_BUFFER_SIZE` | `50000` | in-memory events before spilling to disk |
| `TRACKER_PUBLISH_BATCH` | `200` | events per publisher-confirm round trip |
| `TRACKER_PUBLISH_TIMEOUT` | `5s` | per batch |
| `TRACKER_SPOOL_DIR` | `./var/spool` | disk spool (a volume in Docker) |
| `TRACKER_SPOOL_MAX_MB` | `1024` | spool size cap |
| `TRACKER_SHUTDOWN_TIMEOUT` | `15s` | graceful shutdown budget (half of it for the event flush) |
| **Ingester** | | |
| `INGESTER_CLICKHOUSE_DSN` | `clickhouse://default:@localhost:9000/default` | ClickHouse native protocol |
| `INGESTER_BATCH_SIZE` | `5000` | rows per insert, also the AMQP prefetch |
| `INGESTER_FLUSH_INTERVAL` | `1s` | max age of a partial batch |
| `INGESTER_SHUTDOWN_TIMEOUT` | `30s` | final flush budget |

---

## Testing

```bash
make test               # unit: 142 test cases (table, fuzz-seeded), race detector, 79% coverage of internal/*
make test-integration   # real RabbitMQ + ClickHouse via testcontainers, production migrations (~15 s)
make lint               # golangci-lint (Docker image), 0 issues
make check-alerts       # promtool on the alert rules
make up && make load-test   # k6: ramp to 2,000 req/s, hold 60 s
```

| Load test (one laptop: k6 and the whole stack together) | Result |
|---|---|
| Peak | 2,000 req/s, 153,499 requests |
| Latency p50 / p95 / p99 | 0.15 / 0.25 / **0.63 ms** (target p99 < 20 ms) |
| Errors | 0 |
| Redirects → rows in ClickHouse | **153,499 → 153,499**, 0 duplicates, 0 dropped |
| Busiest component | RabbitMQ (~1 core); tracker 25% CPU, 53 MiB |

More in [docs/testing.md](docs/testing.md): what each test proves, plus the ClickHouse 10M-row benchmark in [docs/data-model.md](docs/data-model.md#5-benchmark-10m-synthetic-clicks).

---

## CI/CD

[.gitlab-ci.yml](.gitlab-ci.yml). It is validated against the official GitLab CI schema, and every job script except `test:integration` was run locally in the CI images. It has not run on a real GitLab runner yet.

| Stage | Jobs |
|---|---|
| lint | `lint:go` (golangci-lint), `lint:alerts` (promtool), `vulncheck` (govulncheck: dependencies **and** the Go standard library) |
| test | `test:unit` (race, JUnit + coverage in the MR widget), `test:integration` (testcontainers on Docker-in-Docker), `test:migrations` (up → down → up) |
| build | `build:image`: tracker + ingester → GitLab Container Registry, tagged with the short SHA, plus `latest` on the default branch and the version on `vX.Y.Z` tags |
| deploy | manual `migrate:<env>` → `deploy:<env>`. Staging from the default branch, production from tags. The rollout command is a stub, with the intended order documented |

Runners need the Docker executor, and privileged mode for the Docker-in-Docker jobs. Secrets are protected, masked CI/CD variables per environment.

**Go version.** The project started on Go 1.25. `govulncheck` showed that 1.25 no longer receives security fixes: 11 standard-library issues, several of them HTTP server crashes, are fixed only in 1.26+. It also found vulnerable `amqp091-go`, `brotli` and `compress` versions. The project now targets Go 1.27 with upgraded dependencies: 0 known vulnerabilities. The `vulncheck` job keeps it that way.

---

## Project layout

```
cmd/
  tracker/          edge HTTP service: verify → 302 → emit event
  ingester/         RabbitMQ → enrich → batch insert into ClickHouse
  linkgen/          CLI: build signed links (make link)
internal/
  link/             link contract: sign / verify, target validation, test vectors
  tracker/          /click handler, error page, public router
  publisher/        buffer → RabbitMQ with confirms, reconnect, disk-spool fallback and replay
  spool/            append-only segmented disk spool
  amqpx/            RabbitMQ topology, confirm sink, consumer
  ingest/           consumer: batching, ack-after-insert, retries, DLQ
  enrich/           UA parsing, bot classification, geo interface, row building
  store/            ClickHouse batch writer
  clientip/         client IP behind trusted proxies, IP truncation
  metrics/          Prometheus metrics for both services
  event/            click event payload (tracker → queue → ingester)
  config/ logging/ ops/   env config, JSON logs + throttling, health and graceful HTTP
  integration/      end-to-end tests against real RabbitMQ + ClickHouse
deploy/
  clickhouse/migrations/  versioned schema (golang-migrate)
  prometheus/alerts.yml   13 alert rules
  rabbitmq/               enabled plugins (management, prometheus)
  k6/load.js              load test, signs links in JavaScript
docs/               architecture, link contract, data model + benchmark, testing
Dockerfile          one multi-stage image per service (--build-arg SERVICE=…), distroless, non-root
docker-compose.yml  local stack incl. one-shot migrate job
.gitlab-ci.yml      lint, vulncheck, tests, images, manual migrate + deploy
```

---

## What I'd do with two more weeks

Ordered by value. Rough effort in brackets.

**Production hardening**
1. **DDoS protection at the edge** [2 d]: HAProxy stick-tables with per-IP connection/request rates, deny or tarpit for abusers, connection caps per backend. Plus a scrubbing/CDN layer for volumetric attacks. The in-app limiter only protects analytics.
2. **Batch many events per AMQP message** [1 d]: RabbitMQ was the busiest component in the load test (~1 core at 2k msg/s). 100 events per message cuts broker work ~100× with the same delivery guarantees.
3. **Prometheus + Grafana in docker-compose** [1 d]: a provisioned dashboard (redirect rate/latency, event pipeline, ingest lag, bot share), alert rules loaded, Alertmanager routing. Plus SLOs: 99.95% of redirects < 50 ms.
4. **Deployment for real** [2 d]: Helm chart or Ansible role (probes, PodDisruptionBudget, resource limits, spool on a persistent volume). Replace the stub deploy job. Run `test:integration` on a real runner.
5. **Secrets and key rotation** [1 d]: HMAC keys from Vault / a cloud secret manager with hot reload. A documented rotation runbook, shared with the transformer.
6. **Supply chain** [0.5 d]: SBOM and image signing (cosign), Renovate for dependency and base-image updates.

**Data quality**

7. **Per-IP limit on click recording (anti click-fraud)** [1–2 d]. Removed from the MVP to keep the scope tight. The design is settled:
   - token bucket per client IP (e.g. 20 rps, burst 40), IPv6 bucketed per /64 so address rotation can't bypass it;
   - the limit decides **only whether a click is recorded, never whether the contact is redirected**, because offices and mobile carriers put many real people behind one IP;
   - over-limit clicks are better **flagged** (`bot_reason = 'rate_limited'`) than dropped, consistent with "flag, don't drop";
   - bounded memory (capped table, idle eviction, fail open when full), a metric for limited clicks and an alert;
   - per replica first; shared state in Redis if per-replica limits prove too loose behind HAProxy round-robin.
8. **GeoIP** [0.5 d]: MaxMind GeoLite2/GeoIP2 behind the existing `GeoResolver` interface, hot-reloaded.
9. **Better scanner detection** [2 d]: delivery timestamps from the sending pipeline (sharper "too fast" rule), known scanner IP ranges, and an offline job that flags bursts (one IP clicking many contacts within seconds).
10. **GDPR flows** [1 d]: export/erase all clicks of a contact (the bloom-filter index already makes the lookup cheap), plus retention per customer contract.

**Scale and product**

11. **Hide ids in links** [1 d]: contract v2 encrypts `a`, `c`, `m`, `ch`, `t` instead of only signing them, so a forwarded link no longer shows our internal ids ([contract.md §2.3](docs/contract.md)).
12. **Short links for SMS** [2 d]: `/c/{token}` resolved from a KV store, together with the transformer team ([contract.md §4](docs/contract.md)).
13. **ClickHouse HA**: replicated tables (ClickHouse Keeper) and backups (clickhouse-backup to S3) [2 d].
14. **Click events for other consumers**: webhooks and real-time automations ("clicked → send follow-up") subscribing to the existing exchange [design 1 d].
