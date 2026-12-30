# Switchyard

Switchyard is a provider-agnostic LLM inference gateway in development.
The gateway serves HTTP health probes and a subset of OpenAI chat
completions with text, streaming and tool calls. Requests go to OpenAI, Anthropic, Gemini, a
self-hosted Ollama server or a deterministic local mock. Only the mock is
enabled by default, and it makes no external calls. With PostgreSQL and Redis,
several teams can share it through [project keys and limits](#projects-and-limits).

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
`switchyard/auto` is an alias for that model unless you
[define it differently](#retries-and-fallback). `GET /v1/models` lists every
model and alias.

These models simulate provider failures.

| Model | HTTP status | Error code |
| --- | --- | --- |
| `mock/error` | 503 | `provider_unavailable` |
| `mock/rate-limit` | 429, with `Retry-After` | `rate_limit_exceeded` |
| `mock/timeout` | 504 | `timeout` |
| `mock/malformed` | 502 | `upstream_error` |
| `mock/unauthorized` | 502 | `upstream_error` |
| `mock/rejected` | 400 | `provider_rejected_request` |
| `mock/interrupted` | 503, or an error event after the first word of a stream | `provider_unavailable` |

The gateway [retries](#retries-and-fallback) some of these first, so they take
a few seconds. `mock/unauthorized` pauses all mock models for 30 seconds, as a
rejected key would.

Every `/v1` response, including errors, has a new `X-Request-ID`. The same
value is `request_id` in the gateway's logs. Each request writes one `request`
line with its status and error code. Each provider call writes one attempt
line with the resolved model. Prompts, completions and keys are never logged.

The mock counts whitespace-separated words for usage. It accepts text
strings or arrays of text blocks, `temperature` from 0 to 2, and either
`max_tokens` or `max_completion_tokens` from 1 to 1024. A limit of 1 returns
`Mock` with finish reason `length`. The context limit is 4096 mock tokens
and the request body limit is 1 MiB. Requests must use
`Content-Type: application/json`. Images, multiple choices and unrecognized
fields are rejected. An assistant message from an earlier
response can be sent back as history, including its null fields.

An assistant message may contain `provider_data`, a Switchyard extension
holding opaque provider state. Send it back unchanged with that message.
The mock never returns it.

### Streaming

Set `"stream": true` to receive server-sent events.

```sh
curl -N http://127.0.0.1:8080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"mock/chat","stream":true,"messages":[{"role":"user","content":"Hello"}]}'
```

A complete answer ends with `data: [DONE]`. If something fails after output
has started, the last event holds an `error` object instead, which OpenAI's
SDKs raise as an exception. Treat a stream without `[DONE]` as incomplete.
`"stream_options": {"include_usage": true}` adds token counts in a last chunk
without choices. `provider_data` arrives whole in the delta that has the
finish reason.

`SWITCHYARD_REQUEST_TIMEOUT` covers the whole stream. A client that reads
nothing for about 10 seconds is disconnected.

### Tools

Send function definitions in `tools`. The gateway passes on the model's calls
and your results but never runs a tool or checks arguments against the
schema. Validate them yourself, since a model can produce invalid JSON. Run
calls only when the finish reason is `tool_calls`. After any other reason, such
as `length`, a call may be cut short even if its arguments look complete.

```sh
curl http://127.0.0.1:8080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"mock/chat","messages":[{"role":"user","content":"Hello"}],
       "tools":[{"type":"function","function":{"name":"lookup"}}]}'
```

The mock calls every offered tool when the last message is from the user.
Return the assistant message, then one `tool` message for each call. Models
differ in how closely they can be directed. An unsupported option returns 400.

| Models | `tool_choice` `required` or a named function | `strict` | `parallel_tool_calls: false` |
| --- | --- | --- | --- |
| OpenAI, `anthropic/claude-haiku-5-5` | Yes | Yes | Yes |
| Other Anthropic models | No | Yes | Yes |
| Gemini | Yes | No | No |
| Ollama | No | No | No |
| Mock | Yes | No | Yes |

An Ollama model must itself support tools. Otherwise a request with tools
returns 400.

## Providers

Setting a provider's key enables it. Put these in the environment of the
gateway only, together with a [gateway key](#authentication), which is then
mandatory. Startup contacts no provider, so a wrong key or an unreachable
service affects only requests for that provider.

| Variable | Models |
| --- | --- |
| `SWITCHYARD_OPENAI_API_KEY` | `openai/gpt-6.3-astra`, `openai/gpt-6.2-sol`, `openai/gpt-6.1-terra`, `openai/gpt-6-luna` |
| `SWITCHYARD_ANTHROPIC_API_KEY` | `anthropic/claude-fable-5-2`, `anthropic/claude-opus-5-6`, `anthropic/claude-sonnet-5-6`, `anthropic/claude-haiku-5-5` |
| `SWITCHYARD_GEMINI_API_KEY` | `gemini/gemini-4-carbon`, `gemini/gemini-4-neon`, `gemini/gemini-helium`, `gemini/gemini-4-hydrogen` |
| `SWITCHYARD_OLLAMA_MODELS` | `ollama/` followed by each name listed |

The last one takes a comma-separated list of models that you have already
pulled, and needs no key.

```sh
ollama pull qwen3:0.6b
SWITCHYARD_OLLAMA_MODELS=qwen3:0.6b make run
```

`SWITCHYARD_OLLAMA_URL` changes the server from `http://127.0.0.1:11434`.
`SWITCHYARD_OLLAMA_CONTEXT_WINDOW` (4096 tokens by default) applies to every
listed model, and a larger one needs more memory. The gateway asks Ollama
about the model before each prompt and refuses models that Ollama would
forward to its hosted service. Use a recent Ollama release (0.40.25 was
tested), since older ones may shorten long prompts silently.

Prompts for hosted models leave your machine under your own agreement with
that provider. Google may use content from the unpaid Gemini tier to improve
its products, so use a paid project for anything private. That tier also
has no access to `gemini-4-carbon` or `gemini-4-neon`, which return 429.

Some differences between providers reach the client.

- Only Ollama and the mock accept `temperature`. The hosted models reject or
  ignore it, so the gateway returns 400.
- Anthropic takes system or developer messages at the start, or between a
  user message and the assistant's reply. Gemini takes them only at the start.
  Other positions return 400.
- Token limits include the model's reasoning, so a low limit can produce an
  empty answer with finish reason `length`. OpenAI rejects limits below 16.
  Without a limit, Anthropic requests use 16,000 tokens.
- Reasoning can take longer than the default 60-second request timeout. Raise
  `SWITCHYARD_REQUEST_TIMEOUT` for the larger models. If an alias has
  [fallbacks](#retries-and-fallback), raise `SWITCHYARD_ATTEMPT_TIMEOUT` too.

A rejected provider key or an exhausted account returns 502 `upstream_error`,
and the attempt log line has the real `error_kind`.

## Retries and fallback

An alias can name several models in order of preference.

```sh
SWITCHYARD_FALLBACKS='demo=mock/error,mock/chat' make run
```

```sh
curl http://127.0.0.1:8080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"demo","messages":[{"role":"user","content":"Hello"}]}'
```

The `model` field of the response names the model that answered. Separate
aliases with semicolons, as in
`fast=openai/gpt-6-luna,anthropic/claude-haiku-5-5;smart=openai/gpt-6.3-astra`.
An alias named `switchyard/auto` replaces the default one. The gateway refuses
to start if a model is unknown or its provider is not configured. It also
refuses an alias whose first model is local and a later one is not.

- A request gets up to three provider calls. Each fallback keeps one, and
  spare ones retry the same model after connection failures, status 429, 5xx
  and timeouts. A model that you request by its ID is never replaced.
- While a fallback remains, a call has 30 seconds to answer, or to start
  streaming. It gets less if the remaining models would run out of time.
  Reasoning counts as silence, so set `SWITCHYARD_ATTEMPT_TIMEOUT` above the
  time that your slowest preferred model needs.
- Nothing is retried once a stream has started, or if the provider rejects
  the request as invalid.
- A model that lacks a requested feature is passed over. A prompt that is too
  long moves on to the next model only from OpenAI and the mock. The other
  providers report it like any invalid request, which is not tried elsewhere.
- Five failures in a row pause a model for 30 seconds. Then one request tries
  it again. A rejected key or an exhausted account pauses the whole provider
  at once. A request for a paused model fails immediately, with
  `Retry-After`. A call that was only cut off to try a fallback does not
  count as a failure.
- An alias can have at most as many models as `SWITCHYARD_MAX_ATTEMPTS`,
  unless that is 1.

A call that timed out can still be billed, so a recovered request can cost
more than one answer. Set `SWITCHYARD_MAX_ATTEMPTS=1` to turn retries and
fallback after a failure off. OpenAI's SDKs also retry on their own, twice by
default. Consider `max_retries=0` in the client.

Each attempt line in the log has its number, its `trigger` (`initial`,
`retry` or `fallback`) and what it came `after`. Pauses and recoveries are
logged too.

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

OpenAI clients send their `api_key` this way. The gateway also refuses to
start with a provider key but no gateway key, since anyone who could reach
the port could spend from that account. Set it before forwarding the port.

This single key suits one user. To share the gateway, use project keys.

## Projects and limits

An organization has teams, a team has projects, and each project has its own
keys and limits. Projects need [PostgreSQL and Redis](#local-infrastructure). Setting these
three variables turns them on, and `SWITCHYARD_API_KEY` is then ignored.

```sh
make infra-up
export SWITCHYARD_DATABASE_URL="postgres://switchyard:$(cut -d= -f2 .env.postgres)@127.0.0.1:5432/switchyard?sslmode=disable"
export SWITCHYARD_REDIS_URL=redis://127.0.0.1:6379
export SWITCHYARD_ADMIN_KEY=$(openssl rand -hex 32)
make migrate
make run
```

Run `make migrate` (or `bin/gateway migrate`) again after every upgrade. In
another terminal with the same admin key, create a project and a key. Each
response has the `id` that the next request needs.

```sh
admin() { curl -s "http://127.0.0.1:8080/admin/v1/$1" -H "Authorization: Bearer $SWITCHYARD_ADMIN_KEY" -H 'Content-Type: application/json' "${@:2}"; }
admin organizations -d '{"name":"Acme"}'
admin teams -d '{"organization_id":"org_...","name":"Search"}'
admin projects -d '{"team_id":"team_...","name":"ranking","requests_per_minute":60,"tokens_per_minute":100000,"concurrent_requests":10}'
admin keys -d '{"project_id":"proj_...","name":"ci"}'
```

The last response contains the `key`, which starts with `sw_`. Use it as the
`api_key` of an OpenAI client. It is shown only once, since the database holds
just its hash.

| Request | Effect |
| --- | --- |
| `GET` on `organizations`, `teams`, `projects` or `keys` | Lists all of them |
| `POST` on the same paths | Creates one |
| `PATCH /admin/v1/projects/{id}` | Replaces all three limits |
| `DELETE /admin/v1/keys/{id}` | Revokes the key at once, on every replica |

The admin key opens only `/admin/v1`, and project keys open only `/v1`.

A project's limits cover all of its keys and all replicas that share the Redis
server. A request over a limit gets 429 `project_limit_exceeded` with
`Retry-After` and reaches no provider.

- The limits per minute refill steadily and can be used up in one burst. A
  request counts once, however many provider calls it needs.
- Tokens are estimated before the request, from its size and its output limit,
  or 1,000 tokens of output without one. Afterwards the real usage of every
  provider call replaces the estimate. If it was higher, the project waits
  longer for its next request. A stream that ends early reports no usage. It
  counts as the estimate, or as what it had streamed if that is more.
- A request that needs more tokens than the project gets per minute returns 400.
- A request holds one of `concurrent_requests` until its answer is complete. If
  a gateway crashes, its requests free their places shortly after
  `SWITCHYARD_REQUEST_TIMEOUT` would have ended them.

If PostgreSQL or Redis cannot be reached, requests get 503
`gateway_unavailable` and are not sent to a provider. The gateway still starts,
and the probes do not cover these services.

PostgreSQL keeps a record of each request that was admitted, with the model,
outcome, times and token counts of every provider call, but no content. These
records are written after the answer, so a crash can lose the latest. They grow
without limit for now. Shutdown may take up to 7 seconds longer than
`SWITCHYARD_SHUTDOWN_TIMEOUT` to free permits and write records, so give the
process that long before you kill it.

Use `sslmode=verify-full` and a `rediss://` URL for services on other hosts.
Give Redis the `noeviction` policy, since an evicted key resets a project's
limits.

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
`SWITCHYARD_MAX_ATTEMPTS` (3 by default, at most 10) and
`SWITCHYARD_ATTEMPT_TIMEOUT` (30s, and at most half of the request timeout)
control [recovery](#retries-and-fallback). `SWITCHYARD_DATABASE_URL`,
`SWITCHYARD_REDIS_URL` and `SWITCHYARD_ADMIN_KEY` enable
[projects](#projects-and-limits), and only work together.

## Development

`make build` creates `bin/gateway`. Run `make fmt`, `make vet`, `make test`
and `make race` before submitting changes. Race tests require cgo and a C compiler on Linux.

### Integration tests

`make test` needs no services. With `make infra-up` running, `make
test-integration` checks the database, the limits and two gateway processes
that share them. It creates temporary databases and leaves your data alone.

The queries are in [queries.sql](internal/storage/postgres/queries.sql) and the tables in
[migrations](internal/storage/postgres/migrations). Run `make generate` after changing either, which
uses Docker to run sqlc. Add a migration rather than editing one that has been applied.

### Live provider tests

`make test` stays offline. To check the adapters against the real services,
export the provider variables above and run `make test-live`. It sends up to
eight short requests to every model of every configured provider, **which
costs money** with hosted ones. Providers without configuration are skipped.

### OpenAI SDK compatibility

Use a separate Python environment for the official client tests. Installation
requires package access. The tests start the built gateway on a temporary
loopback port and need no credentials or running services.

```sh
python3 -m venv /tmp/switchyard-sdk
/tmp/switchyard-sdk/bin/python -m pip install -r tests/compat/requirements.txt
make test-sdk PYTHON=/tmp/switchyard-sdk/bin/python
```
