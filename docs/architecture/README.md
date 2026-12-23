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
checks. The gateway has no clients for either service. Developers can start
the gateway and run Go tests with both services stopped.

### Phase 1 request path

`POST /v1/chat/completions` passes through [authentication and request logging](../../internal/api/server.go),
the [HTTP translator](../../internal/api/chat.go) and
[execution](../../internal/execution/execution.go). Execution resolves the model in the
[registry](../../internal/registry/registry.go) and makes one
[mock provider](../../internal/providers/mock/mock.go) attempt. `GET /v1/models` lists the registry. The
[domain](../../internal/domain/chat.go) has no transport dependencies.
The gateway assigns request and attempt IDs separately, preserves the
requested model and reports the resolved model. It logs one line per request
and one per attempt, joined by request ID. An optional static key protects
`/v1` and is mandatory off loopback. No provider credentials or external
services are involved. See the [supported request subset](../../README.md#try-a-chat-completion).

## Target architecture

The following diagram shows the eventual request path. Project authentication,
distributed admission, dynamic routing, accounting, streaming and the
management API are future work.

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
concrete consumers appear. The future management API under `/admin/v1` shares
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

OpenAI, Anthropic, Gemini and optional Ollama follow in Phase 2. An absent
Ollama installation must leave other providers usable. vLLM is deferred.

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

When a decision changes, add a numbered record with context, decision,
alternatives and consequences. Link the superseding record from the old one
and update the affected contracts.
