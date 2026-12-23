# Switchyard

Switchyard is a provider-agnostic LLM inference gateway in development.
The gateway serves HTTP health probes and a non-streaming, text-only subset
of OpenAI chat completions through a deterministic local mock. It makes no
external inference calls. Local PostgreSQL and Redis services are optional.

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
A second signal exits immediately.

## Try a chat completion

```sh
curl -i http://127.0.0.1:8080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"mock/chat","messages":[{"role":"user","content":"Hello"}]}'
```

`mock/chat` returns `Mock response` after a simulated 10 ms delay.
`switchyard/auto` is a fixed alias for that model. `GET /v1/models` lists
every model and alias. Use only synthetic input for now.

These models simulate provider failures.

| Model | HTTP status | Error code |
| --- | --- | --- |
| `mock/error` | 503 | `provider_unavailable` |
| `mock/rate-limit` | 429, with `Retry-After` | `rate_limit_exceeded` |
| `mock/timeout` | 504 | `timeout` |
| `mock/malformed` | 502 | `upstream_error` |
| `mock/unauthorized` | 502 | `upstream_error` |
| `mock/rejected` | 400 | `provider_rejected_request` |

Every `/v1` response, including errors, has a new `X-Request-ID`. The same
value is `request_id` in the gateway's logs. Each request writes one `request`
line with its status and error code. Each provider call writes one attempt
line with the resolved model. Prompts, completions and keys are never logged.

The mock counts whitespace-separated words for usage. It accepts text
strings or arrays of text blocks, `temperature` from 0 to 2, and either
`max_tokens` or `max_completion_tokens` from 1 to 1024. A limit of 1 returns
`Mock` with finish reason `length`. The context limit is 4096 mock tokens
and the request body limit is 1 MiB. Requests must use
`Content-Type: application/json`. Streaming, tools, images, multiple choices
and unrecognized fields are rejected. An assistant message from an earlier
response can be sent back as history, including its null fields.

An assistant message may contain `provider_data`, a Switchyard extension
holding opaque provider state. Send it back unchanged with that message.
The mock never returns it.

## Authentication

Set `SWITCHYARD_API_KEY` to require a bearer token on every `/v1` route.
The probes stay open. The gateway refuses to start without a key on any
address other than loopback.

```sh
export SWITCHYARD_API_KEY=$(openssl rand -hex 32)
make run
```

In another terminal with the same variable set, send the key.

```sh
curl -i http://127.0.0.1:8080/v1/models -H "Authorization: Bearer $SWITCHYARD_API_KEY"
```

OpenAI clients send their `api_key` this way. This single shared key is a
stopgap until project keys arrive in Phase 5. Set it before forwarding the
port or adding real provider credentials.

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
and positive Go durations. The default address binds to loopback only.
`SWITCHYARD_REQUEST_TIMEOUT` (60s by default) bounds inference after the
request body arrives. A longer completion than `SWITCHYARD_SHUTDOWN_TIMEOUT`
can be cut off during shutdown, so raise that too if it matters.

## Development

`make build` creates `bin/gateway`. Run `make fmt`, `make vet`, `make test`
and `make race` before submitting changes. Race tests require cgo and a C compiler on Linux.

### OpenAI SDK compatibility

Use a separate Python environment for the official client tests. Installation
requires package access. The tests start the built gateway on a temporary
loopback port and need no credentials or running services.

```sh
python3 -m venv /tmp/switchyard-sdk
/tmp/switchyard-sdk/bin/python -m pip install -r tests/compat/requirements.txt
make test-sdk PYTHON=/tmp/switchyard-sdk/bin/python
```
