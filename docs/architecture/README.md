# Switchyard architecture

## What runs today

[The gateway process](../../cmd/gateway/main.go) reads [environment configuration](../../internal/config/config.go),
opens one HTTP listener and writes structured logs to stderr. The
[probes](../../internal/api/health.go) report process state.

| Request | While serving | During shutdown, if the handler is reached |
| --- | --- | --- |
| `GET /healthz` | 200, `ok` | 200, `ok` |
| `GET /readyz` | 200, `ready` | 503, `not ready` |

SIGINT or SIGTERM cancels the process context. The server stops accepting
connections and drains active requests up to the configured shutdown timeout.
After the listener closes, a new probe may fail to connect.

[Local PostgreSQL and Redis](../../docker-compose.yml) have their own health
checks. The gateway uses them only for [projects](#projects-and-admission). Developers can
start the gateway and run Go unit tests with both services stopped.

### Request path

`POST /v1/chat/completions` passes through [authentication and request logging](../../internal/api/server.go),
the [HTTP translator](../../internal/api/chat.go) and
[execution](../../internal/execution/execution.go). Execution resolves the name in the
[registry](../../internal/registry/registry.go) to one model or a chain of them. It makes
one or more attempts through their [provider adapters](#provider-adapters). `GET /v1/models` lists the registry. The
[domain](../../internal/domain/chat.go) has no transport dependencies.
The gateway assigns request and attempt IDs separately, preserves the
requested model and reports the resolved model. It logs one line per request
and one per attempt, joined by request ID. A static key or project keys protect
`/v1`. One of them is mandatory off loopback or with any provider key. See the
[supported request subset](../../README.md#try-a-chat-completion).

For a streamed answer, the [HTTP layer](../../internal/api/stream.go) pulls one
[canonical event](../../internal/domain/stream.go) at a time through execution
from the adapter and writes it before asking for the next. Execution checks
the order of events and logs the attempt when the stream ends.

### Projects and admission

With a database, a Redis server and an admin key configured, the gateway serves
projects. [PostgreSQL](../../internal/storage/postgres/postgres.go) stores organizations, teams,
projects with their limits and hashed keys. Every request looks up its key
there. The [management API](../../internal/api/admin.go) under `/admin/v1` has a key of its own.

The [admission gate](../../internal/admission/admission.go) stands between the HTTP layer and
execution. It estimates a request's tokens, and one
[Redis script](../../internal/admission/limiter.go) checks the project's requests, tokens and
concurrency together. When the answer ends, the gate returns the permit,
corrects the tokens with the usage of every attempt and records the request in
PostgreSQL. If either service fails, no request is dispatched.

A connection to either is opened when first needed. A separate command,
`gateway migrate`, creates and updates the tables.

### Recovery from failures

The [attempt policy](../../internal/execution/policy.go) decides whether a failure leads to a
retry, the next model of an alias or an error, within one deadline and one
attempt limit. For a stream, this ends with the first event.
[Circuit breakers](../../internal/execution/health.go) pause a model or provider that keeps
failing. They live in this process and are lost on restart.

### Provider adapters

| Adapter | Upstream API | Enabled by |
| --- | --- | --- |
| [OpenAI](../../internal/providers/openai/openai.go) | Responses | API key |
| [Anthropic](../../internal/providers/anthropic/anthropic.go) | Messages | API key |
| [Gemini](../../internal/providers/gemini/gemini.go) | `generateContent`, `streamGenerateContent` | API key |
| [Ollama](../../internal/providers/ollama/ollama.go) | Native chat | List of models |
| [Mock](../../internal/providers/mock/mock.go) | None | Always |

The HTTP adapters share a [client](../../internal/providers/upstream/upstream.go) that makes
one bounded JSON exchange or reads a [stream of events](../../internal/providers/upstream/stream.go),
follows no redirects and turns failures into domain errors. Each hosted adapter has a catalog of models with limits, features,
prices, deployment and data policy. The registry validates that metadata at
startup without contacting anyone. Prices and data policy are recorded for
policy-based routing and accounting, which do not exist yet.

## Target architecture

The following diagram shows the eventual request path. Dynamic routing, project
routing policies, budgets and settlement are future work. So are the management
endpoints for them.

```text
Client
  │  POST /v1/chat/completions
  ▼
HTTP ingress ── authenticate project, validate, normalize
  │
  ├─ Admission ────────────────────── Redis (shared limits and permits)
  ├─ Routing ──────────────────────── model registry and project policy
  ├─ Budget reservation ───────────── PostgreSQL (authorized exposure)
  │
  ▼
Execution ── one or more attempts ── provider adapters ── upstreams
  │
  ├─ Usage and settlement ─────────── PostgreSQL (per attempt)
  └─ Permit release and adjustment ── Redis
```

Execution returns canonical results to HTTP ingress. For a stream, the
handler forwards events as they arrive. Accounting continues even if the
client disconnects. The [request contracts](contracts.md) define which
failures stop the request and which can start another attempt.

### Ownership and dependencies

| Owner | Responsibility | Boundary |
| --- | --- | --- |
| Process | Load configuration, wire dependencies and manage shutdown | Keep policy out of `cmd/gateway` |
| HTTP ingress | Decode compatible requests, authorize access, encode responses and errors | No provider-specific branches |
| Domain | Define shared values, validation and error meanings | Independent of transport, SDKs and storage |
| Registry and routing | Describe models and produce eligible choices | No upstream calls during selection |
| Admission and accounting | Enforce shared limits, reserve funds and reconcile usage | Keep storage operations behind the owning component |
| Execution | Manage deadlines, attempts, fallback and stream lifetime | Use the provider contract and enforce routing decisions |
| Provider adapter | Translate one upstream protocol, including errors and usage | No cross-provider routing, billing or hidden retries |

These are responsibilities within one Go application. Create packages as
concrete consumers appear. The management API under `/admin/v1` shares
the process but uses separate admin authorization. A project inference key
cannot confer management access. Scope policy, usage and budget records to
the authenticated project.

### Phase 1 implementation

1. **1A** defines canonical values and validation with table-driven tests.
2. **1B** introduces the provider contract and deterministic mock with
   offline tests of cancellation, unsupported capabilities, failures and usage.
   Every adapter must pass the same [contract suite](../../internal/providers/providertest/providertest.go).
3. **1C** exposes chat completions and the model list through the mock.
4. **1D** verifies the supported HTTP surface with [OpenAI SDK compatibility tests](../../tests/compat/test_chat.py).

### Phase 2 implementation

OpenAI (**2A**), Anthropic (**2B**), Gemini (**2C**) and optional Ollama
(**2D**) complete text requests. An absent Ollama installation leaves other
providers usable. [Live tests](../../internal/providers/live_test.go) are opt-in. vLLM is deferred.

### Phase 3 implementation

Every adapter streams canonical events and transports tool calls and results.
The contract suite covers both, along with broken, abandoned and cancelled
streams.

### Phase 4 implementation

Execution retries, falls back along configured aliases and pauses failing
models. Tests script the failures and run on simulated time.

### Phase 5 implementation

Project keys, shared limits and request records. [Integration tests](../../cmd/gateway/integration_test.go)
run two gateways against real services, cut their connections and kill one.

## Architecture decision records

Each record explains a design choice. The [current runtime](#what-runs-today)
is the reference for which features have shipped.

| Decision | Main consequence |
| --- | --- |
| [0001 · Modular Go monolith](../adr/0001-modular-monolith.md) | One deployment with explicit internal boundaries |
| [0002 · Canonical inference contract](../adr/0002-canonical-inference.md) | HTTP and provider translations evolve independently |
| [0003 · State ownership](../adr/0003-state-ownership.md) | Durable liabilities survive loss of admission state |
| [0004 · Routing and fallback](../adr/0004-routing-and-fallback.md) | Every attempt must satisfy project policy and respect committed output |
| [0005 · Opaque provider state](../adr/0005-opaque-provider-state.md) | Clients return provider reasoning unchanged through an API extension |
| [0006 · Provider adapters](../adr/0006-provider-adapters.md) | Small HTTP adapters with a checked model catalog, and no provider SDKs |
| [0007 · Streaming and tools](../adr/0007-streaming-and-tools.md) | Ordered events without read-ahead, and tool calls that are never executed |
| [0008 · Retries and breakers](../adr/0008-retries-and-breakers.md) | Every fallback gets a chance, and failing models are paused |
| [0009 · Projects and admission](../adr/0009-projects-and-admission.md) | Shared limits in one Redis script, keys checked on every request, and no service means no dispatch |

When a decision changes, add a numbered record with context, decision,
alternatives and consequences. Link the superseding record from the old one
and update the affected contracts.
