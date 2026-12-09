# Testing

| Layer | What | Command | Needs |
|---|---|---|---|
| Unit | Every `internal/*` package, race detector on | `make test` | Go |
| Fuzz | Link parser: nothing it accepts may be an unsafe redirect | `go test -fuzz FuzzParse ./internal/link` | Go |
| Contract vectors | Signing reproduces `internal/link/testdata/vectors.json`. The transformer can check its port against the same file | part of `make test` | Go |
| Integration | Real HTTP → RabbitMQ → ingester → ClickHouse, production migrations | `make test-integration` | Docker |
| Load | k6 burst to 2,000 req/s against the full compose stack | `make up && make load-test` | Docker |
| Lint | golangci-lint (errcheck, gosec, staticcheck, noctx, bodyclose, …) and `promtool` for alert rules | `make lint`, `make check-alerts` | Docker |
| Vulnerabilities | govulncheck: dependencies and the Go standard library | `go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...` | Go |

## Unit tests

72 test, fuzz and benchmark functions (142 test cases with subtests). Coverage of `internal/*` is **79%**. The CI badge shows ~70%, because it also counts `cmd/*` wiring, which the integration and load tests exercise instead. Per package: link 88%, tracker 93%, publisher 86%, ingest 84%, enrich 97%, spool 85%, ops 88%. `amqpx` and `store` are thin wrappers over the drivers. The integration tests cover them, not mocks.

Tests worth reading first:
- `internal/link`: tampering with every parameter, key rotation, parameter pollution, unsafe targets even with a valid signature, fuzzing.
- `internal/publisher`: a fake broker that goes down and comes back. Covers outage at start, connection loss mid-stream, nacks, buffer overflow without blocking `Emit`, spool full, shutdown flush, and replay after a process restart.
- `internal/ingest`: ack only after a successful insert, poison → DLQ without blocking the batch, reconnect with redelivery, bounded shutdown while ClickHouse is down.

## Integration tests

`internal/integration` (build tag `integration`) starts RabbitMQ 4.1 and ClickHouse 25.8 with [testcontainers-go](https://golang.testcontainers.org/), the same images as docker-compose. It applies the **production migration files**, then:

| Test | Proves |
|---|---|
| `TestClickToClickHouse` | 50 human + 5 HEAD clicks through a real HTTP server end up as 55 enriched rows: truncated IP, host/path, device, `seconds_to_click` ALIAS, `head` bot flag, MV aggregate. A tampered link is rejected and stored nowhere |
| `TestRedeliveryIsDeduplicated` | The same event 3× **in one batch** collapses on insert (`optimize_on_insert`). **In separate batches** it is 3 raw rows until a merge, 1 with `FINAL` / `uniqExact(event_id)` |
| `TestPoisonMessageGoesToDLQ` | An undecodable message lands in `<queue>.dlq`, and the good message behind it is still stored |

Each test uses its own exchange/queue and account ids, so tests are isolated. The full run takes ~12 s including container start.

## Load test

[deploy/k6/load.js](../deploy/k6/load.js). **Links are signed in JavaScript** from the spec in `contract.md`, which doubles as a cross-language contract check. Traffic shape: ramp to 2,000 req/s, hold 60 s, 20 accounts, 100k contacts, 50k client IPs, mixed mobile/desktop UAs.

Environment: everything (k6, tracker, RabbitMQ, ingester, ClickHouse) on **one laptop** (Apple Silicon, Docker Desktop, 8 GB VM). The numbers are a lower bound for dedicated hosts.

| Metric | Result | Target |
|---|---|---|
| Peak rate | 2,000 req/s (153,499 requests in 100 s incl. ramps) | 2,000 |
| Latency p50 / p95 / p99 | **0.15 / 0.25 / 0.63 ms** | p99 < 20 ms |
| Max latency | 46 ms (single outlier) | — |
| Failed requests | **0** | < 0.1% |
| Redirects (302) vs rows in ClickHouse | **153,499 = 153,499**, 0 duplicates, 0 spooled, 0 dropped | no loss |
| Ingest | 146 batches (~1,060 rows each), 0 insert errors, rows visible within ~1 s | — |
| CPU at peak | tracker 25%, ingester 15%, ClickHouse 9%, **RabbitMQ 98%** | — |
| Memory at peak | tracker 53 MiB, ingester 32 MiB | — |

**Finding: RabbitMQ is the busiest component.** One message per click, persisted to a quorum queue with publisher confirms, costs about one core at 2k msg/s. It has headroom for the expected peak (~500 req/s) but would be the first bottleneck. Cheap fix: put many events into one AMQP message (the publisher already batches 200 per confirm round trip). That cuts broker work ~100×. Listed in README "two more weeks".
