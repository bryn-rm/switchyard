.PHONY: build run migrate generate test test-live test-integration race fmt vet test-sdk

PYTHON ?= python3

build:
	go build -o bin/gateway ./cmd/gateway

run: build
	./bin/gateway

# Creates or updates the tables in SWITCHYARD_DATABASE_URL.
migrate: build
	./bin/gateway migrate

# Rewrites the query code after a change to the SQL files. Needs Docker.
generate:
	docker run --rm -u "$$(id -u):$$(id -g)" -v "$(CURDIR)/internal/storage/postgres:/src" -w /src sqlc/sqlc:1.32.0 generate

test:
	go test ./...

# Needs make infra-up. The tests use databases and Redis keys of their own.
test-integration:
	@set -e; . ./.env.postgres; \
		database=$$(docker compose port postgres 5432); \
		redis=$$(docker compose port redis 6379); \
		SWITCHYARD_TEST_DATABASE_URL="postgres://switchyard:$$POSTGRES_PASSWORD@$$database/switchyard?sslmode=disable" \
		SWITCHYARD_TEST_REDIS_URL="redis://$$redis" \
		go test -count=1 -run Integration ./cmd/gateway ./internal/admission ./internal/storage/postgres

# Calls every configured provider and can cost money.
test-live:
	SWITCHYARD_LIVE_TESTS=1 go test -count=1 -v -run TestLive ./internal/providers

test-sdk: build
	$(PYTHON) tests/compat/test_chat.py -v

race:
	go test -race ./...

fmt:
	go fmt ./...

vet:
	go vet ./...

.PHONY: infra-up infra-down infra-status

.env.postgres:
	@set -e; tmp=$$(mktemp .env.postgres.XXXXXX); \
		trap 'rm -f "$$tmp"' EXIT; \
		password=$$(openssl rand -hex 32); \
		printf 'POSTGRES_PASSWORD=%s\n' "$$password" > "$$tmp"; \
		ln "$$tmp" $@

infra-up: .env.postgres
	docker compose up --wait --wait-timeout 90

infra-down:
	docker compose down

infra-status:
	docker compose ps
