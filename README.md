# Switchyard

Switchyard is a provider-agnostic LLM inference gateway in development.
The gateway serves HTTP health probes. Local PostgreSQL and Redis services
are optional. The gateway does not use them yet or serve inference requests.

The [architecture overview](docs/architecture/README.md) maps the running
gateway to the planned design and links the decision records. See the
[inference contracts](docs/architecture/contracts.md) for request handling,
provider responsibilities and failure cases.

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

## Local infrastructure

With Docker, Compose (with `up --wait --wait-timeout`) and OpenSSL, run the following
from the repository root.

```sh
make infra-up
make infra-status
```

Startup waits for an authenticated PostgreSQL query and a Redis `PONG`.
Both ports bind to loopback. Keep these services private, especially Redis,
which runs without authentication for local development.

| Service | Default address | Storage |
| --- | --- | --- |
| PostgreSQL 17 | `127.0.0.1:5432` | Named volume `postgres_data` |
| Redis 7.4 | `127.0.0.1:6379` | In memory, cleared on restart |

The PostgreSQL database and user are both `switchyard`. On first startup,
Make generates a password in the Git-ignored `.env.postgres`. Keep this file
with your local volume. Regenerating it won't change an existing database's
password. To use the bundled clients, run either command.

```sh
docker compose exec postgres psql -U switchyard -d switchyard
docker compose exec redis redis-cli
```

If the host ports are busy, set `POSTGRES_PORT` and `REDIS_PORT` in a local
`.env` file or prefix `make infra-up` with the overrides. Compose reads
`.env` automatically. Run `make infra-down` to remove the containers and
network while retaining PostgreSQL data.

## Gateway configuration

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
