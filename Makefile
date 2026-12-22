.PHONY: build run test race fmt vet

build:
	go build -o bin/gateway ./cmd/gateway

run: build
	./bin/gateway

test:
	go test ./...

race:
	go test -race ./...

fmt:
	go fmt ./...

vet:
	go vet ./...
