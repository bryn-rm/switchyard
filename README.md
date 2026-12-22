# Switchyard

Switchyard is a provider-agnostic LLM inference gateway in development.
Phase 0A provides only the HTTP server and health probes. There is no inference API yet.

## Run locally

Use Go 1.26 or newer and Make. No credentials or external services are required.

```sh
make run
```

In another terminal, check both probes.

```sh
curl -i http://127.0.0.1:8080/healthz
curl -i http://127.0.0.1:8080/readyz
```

Both return HTTP 200 during normal operation. Liveness reports `ok`.
Readiness reports `ready` while the process is accepting work. On Ctrl+C
or SIGTERM, readiness switches to 503 and the server stops accepting
connections. Active requests have up to 10 seconds by default to finish.

## Configuration

Unset or empty variables use the defaults in [.env.example](.env.example).
The gateway reads the process environment and writes JSON logs to stderr.
It does not load dotenv files automatically.

```sh
SWITCHYARD_ADDR=127.0.0.1:9000 SWITCHYARD_LOG_LEVEL=debug SWITCHYARD_SHUTDOWN_TIMEOUT=5s make run
```

Use a host and numeric port, a slog level (debug, info, warn, error),
and a positive Go duration. The default address binds to loopback only.

## Development

`make build` creates `bin/gateway`. Run `make fmt`, `make vet`, `make test`
and `make race` before submitting changes. Race tests require cgo and a C compiler on Linux.
