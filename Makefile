.PHONY: build run test race fmt vet test-sdk

PYTHON ?= python3

build:
	go build -o bin/gateway ./cmd/gateway

run: build
	./bin/gateway

test:
	go test ./...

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
