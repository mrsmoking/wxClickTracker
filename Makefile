SHELL := /bin/bash
.DEFAULT_GOAL := help

GO        ?= go
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS   := -s -w -X main.version=$(VERSION)
BIN       := bin
SERVICES  := tracker ingester linkgen
# golangci-lint runs from its Docker image unless a local binary is given: make lint GOLANGCI=golangci-lint
GOLANGCI  ?= docker run --rm -v "$(CURDIR)":/app -v "$$(go env GOMODCACHE)":/go/pkg/mod -w /app golangci/golangci-lint:v2.14.0 golangci-lint
K6_IMAGE  ?= grafana/k6:1.4.2

.PHONY: help
help: ## Show this help
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-14s\033[0m %s\n",$$1,$$2}'

.PHONY: build
build: ## Build all binaries into ./bin
	@mkdir -p $(BIN)
	@for s in $(SERVICES); do \
		CGO_ENABLED=0 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o $(BIN)/$$s ./cmd/$$s || exit 1; \
	done

.PHONY: test
test: ## Run unit tests with the race detector
	$(GO) test -race -count=1 ./...

.PHONY: test-integration
test-integration: ## Run integration tests (needs Docker)
	$(GO) test -race -count=1 -tags=integration ./...

.PHONY: cover
cover: ## Unit tests with coverage report
	$(GO) test -count=1 -coverprofile=coverage.out ./...
	$(GO) tool cover -func=coverage.out | tail -1

.PHONY: lint
lint: ## Run golangci-lint (includes integration-tagged files)
	$(GOLANGCI) run --build-tags=integration ./...

.PHONY: load-test
load-test: ## k6 burst to 2,000 req/s against the compose stack (make up first). RATE=… HOLD=…
	docker run --rm -i --network wxclicktracker_default -v "$(CURDIR)/deploy/k6:/scripts:ro" \
		-e RATE=$(or $(RATE),2000) -e HOLD=$(or $(HOLD),60s) -e ACCOUNT=$(or $(ACCOUNT),900000) \
		$(K6_IMAGE) run --summary-trend-stats="avg,med,p(95),p(99),max" /scripts/load.js

.PHONY: fmt
fmt: ## Format code
	$(GO) fmt ./...

.PHONY: vet
vet: ## go vet
	$(GO) vet ./...

.PHONY: tidy
tidy: ## Tidy go.mod
	$(GO) mod tidy

.PHONY: up
up: ## Start the full local stack (tracker, ingester, RabbitMQ, ClickHouse)
	docker compose up -d --build

.PHONY: down
down: ## Stop the local stack
	docker compose down

.PHONY: clean-data
clean-data: ## Stop the stack and delete its volumes
	docker compose down -v

.PHONY: clicks
clicks: ## Show the 10 latest clicks stored in ClickHouse
	@docker compose exec -T clickhouse clickhouse-client --user tracker --password tracker -d tracking \
		--format PrettyCompactMonoBlock -q "SELECT received_at, account_id AS acc, contact_id AS contact, \
		message_id AS msg, channel, target_host, device_type, os, browser, toString(ip_trunc) AS ip, \
		seconds_to_click AS ttc, is_bot, bot_reason FROM clicks ORDER BY received_at DESC LIMIT 10"

.PHONY: logs
logs: ## Tail service logs
	docker compose logs -f tracker ingester

.PHONY: run-tracker
run-tracker: ## Run the tracker locally against the compose infrastructure
	set -a; [ -f .env ] && source .env; set +a; $(GO) run ./cmd/tracker

.PHONY: run-ingester
run-ingester: ## Run the ingester locally against the compose infrastructure
	set -a; [ -f .env ] && source .env; set +a; $(GO) run ./cmd/ingester

.PHONY: link
link: ## Print a signed demo link: make link URL=https://example.com/p [ARGS="-a 1 -c 2 -m 3 -ch sms"]
	@set -a; [ -f .env ] && source .env; set +a; \
	TRACKER_HMAC_KEYS="$${TRACKER_HMAC_KEYS:-k1:E3Ek3P3y4E8Ifx+BECAjjtk/xdz+/XAxaNfpqEOlvC4=}" \
	$(GO) run ./cmd/linkgen -base "$${BASE:-http://localhost:$${TRACKER_PORT:-8080}/click}" -url "$(URL)" $(ARGS)

.PHONY: clean
clean: ## Remove build artifacts
	rm -rf $(BIN) coverage.out var

MIGRATE_DB ?= clickhouse://clickhouse:9000?username=tracker&password=tracker&database=tracking&x-multi-statement=true&x-migrations-table-engine=MergeTree

.PHONY: migrate
migrate: ## Apply ClickHouse migrations (runs automatically on make up)
	docker compose run --rm migrate

.PHONY: migrate-down
migrate-down: ## Roll back the last ClickHouse migration
	docker compose run --rm migrate -path=/migrations -database='$(MIGRATE_DB)' down 1

.PHONY: migration
migration: ## Create a new migration: make migration NAME=add_something
	docker run --rm --user "$$(id -u):$$(id -g)" -v "$(CURDIR)/deploy/clickhouse/migrations:/migrations" \
		migrate/migrate:v4.20.1 create -ext sql -dir /migrations -seq $(NAME)

.PHONY: check-alerts
check-alerts: ## Validate Prometheus alert rules with promtool
	docker run --rm --entrypoint promtool -v "$(CURDIR)/deploy/prometheus:/rules:ro" prom/prometheus:v3.5.0 check rules /rules/alerts.yml
