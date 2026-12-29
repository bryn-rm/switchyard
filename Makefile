.PHONY: build run test test-live race fmt vet test-sdk

PYTHON ?= python3

build:
	go build -o bin/gateway ./cmd/gateway

run: build
	./bin/gateway

test:
	go test ./...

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
