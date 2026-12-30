# Inference contracts

These requirements cover the [current and planned request paths](README.md).
The gateway implements one text completion per request, streamed or not,
with tool calls and a configurable execution deadline that starts once the
body is read. The registry resolves an exact ID or an alias with its chain of
models once. The retry and fallback rules below apply today, and so do the
admission rules when projects are enabled. Budget and settlement rules apply
once those capabilities are introduced.

## One request, multiple attempts

A request represents the client's intent. Assign it one gateway request ID
at ingress. Keep the requested model or alias immutable. Each upstream call,
including a retry to the same model, gets a distinct attempt ID linked to the
request. Record the resolved provider and model, outcome and usage per attempt.
An upstream request ID, when supplied, is separate from both gateway IDs.

### Canonical values

| Value | Information to preserve | Validation or invariant |
| --- | --- | --- |
| Request | Requested model, ordered messages, generation options, stream intent and tool definitions | Require a model and messages. Preserve the distinction between omitted options and explicit zero values. |
| Message and content | Role, ordered typed content blocks, tool calls and tool result references | Reject malformed role/content combinations. Preserve block order and tool call IDs. Assistant and tool text may be empty. |
| Provider data | Opaque provider state for one assistant message, with the provider that produced it | Return it only to that provider. Never log or interpret it outside the adapter. |
| Tool definition and choice | Name, description, argument schema as written, strictness, and whether a call is optional, required, named or limited to one | Require unique names that every provider accepts. Reject a choice or strictness that the model cannot honor. |
| Tool call and result | Call ID, name and the model's own argument text | Every call needs exactly one result directly after it. Transport both without executing tools or checking arguments against the schema. |
| Model and capabilities | Logical ID, provider, upstream ID, context and output limits, modalities, streaming, tools with their choices, structured output, temperature, deployment and data policy | Check requested features and limits before dispatch. Unknown support cannot satisfy a required feature. A feature stays off until the adapter implements it, even if the model has it. |
| Price | Version, effective date and integer rates for input, cache reads, cache writes and output, with an optional tier for long input | Validate at startup. A hosted model without a price cannot be registered. |
| Response | Actual model, ordered choices, assistant content, tool calls, finish reasons and usage | Preserve the selected model even when the request used an alias. |
| Finish reason | Normal stop, length limit, tool calls, filtering or unknown outcome | An unknown upstream reason must never become a normal stop by default. |
| Usage | Input, output and total tokens when available, cached input portions, plus whether counts are reported, estimated or unknown | Reject negative counts. Input includes cached tokens. Missing usage cannot establish zero cost. |
| Stream event | A text fragment, a tool call fragment with its index, or the outcome with finish reason, usage and provider data | Calls start in index order with an ID and name. Emit one outcome and no further events. A stream that ends without one has failed. |
| Caller | Project, key and the project's limits | Comes only from the key that authenticated the request. Limits, permits and records use this project alone. |
| Attempt record | Attempt ID, number, model, outcome, times and usage | Report each attempt once, when it ends, with the bytes it streamed. Unknown usage stays unknown and is never stored as zero. |
| Provider error | Stable category, safe description, retry information and optional upstream correlation ID | Keep credentials, raw responses and provider-specific error types out of public errors. |

Representing a feature in the domain does not enable it at the HTTP boundary.
Reject unsupported semantics explicitly. For example, a request requiring
tools cannot be converted to plain text just to fit a model.

## Provider and HTTP boundaries

The [provider operations](../../internal/providers/provider.go) are identity (`ID`), offline model
metadata (`Model`), one completion (`Complete`) and one event stream
(`Stream`). Completion and streaming receive a context and a canonical
request resolved to one upstream model. Each call represents at most one
upstream attempt. Return a canonical result or a classified error: a request
error, a provider error or the context's error. Execution replaces anything
else with a generic upstream failure and logs only its Go type, since raw
client errors can contain URLs, keys or prompts. Every adapter must pass the
[contract suite](../../internal/providers/providertest/providertest.go) with offline fixtures.

Provider errors distinguish rate limits, exhausted accounts, unavailability,
timeouts, rejected credentials, forbidden models, rejected requests and other
upstream failures. An exhausted account is never retryable, even when the provider
reports it as status 429. Clients see rejected gateway credentials and
exhausted accounts as a generic upstream failure. The attempt log records the
real category. A model unknown to the provider is reported as not found.

Data policy says where a prompt may go. `local_only` never leaves the
gateway's machine. `operator_hosted` goes to another host the operator chose,
and `third_party` to a hosted provider under the operator's terms. Only
`local_only` can satisfy a private request. The Ollama adapter checks the
server's own metadata before each prompt, because Ollama can also forward a
model to its hosted service.

Clients can alter the provider data they return. Before replaying it, an
adapter checks that it holds only assistant text, reasoning and tool calls. Other content
could refer to files or stored responses in the operator's account.

The context given to a stream governs its whole life. The HTTP layer closes an
opened stream on every exit path, and execution records an abandoned one.
Adapters must stop upstream work on cancellation or closing, bound buffering,
read only on request and surface malformed or prematurely terminated streams
as failures. A failure after the first event reaches the client as an `error`
event without the closing `[DONE]`. The HTTP layer
owns OpenAI-compatible JSON, server-sent events and public error mapping.
Adapters must never write to an HTTP response writer.

## Failure and retry rules

| Condition | Required action |
| --- | --- |
| Invalid request, denied access or no eligible model | Reject before inference. Keep validation, authorization and capability errors distinguishable. |
| Unknown or revoked project key | Reject with 401 before reading the body. |
| Project over a limit | Reject with 429 and the time to wait. Take nothing from any limit. |
| Key lookup or shared admission required, and PostgreSQL or Redis unavailable | Fail closed with 503. Do not dispatch using a cached key or a replica-local allowance. |
| Budget required and reservation denied or unconfirmed | Stop before dispatch. Release any acquired concurrency permit. |
| Connection failure, upstream 429, 5xx or timeout | Retry with backoff and jitter while time and spare attempts remain, then use the next model. |
| The attempt's own time limit passed | Use the next model. Do not repeat the slow one or count a failure against it. |
| The answer ended for an unknown reason | Treat it as an upstream failure. Use the next model if nothing has been sent. |
| The request does not suit one model, such as a prompt that its provider reports as too long | Use the next model without counting a failure against this one. |
| Model or provider paused after failures | Skip it. If no other model is left, return the error that caused the pause. |
| Provider credentials rejected, account exhausted or capability unavailable | Do not repeat the same failing configuration. Only consider an eligible, policy-authorized alternative. |
| Client cancellation or exhausted request deadline | Cancel upstream work, stop retries and retain any outstanding accounting obligations. |
| Output committed, then upstream failure | Terminate the response as failed. Never splice a second provider into the stream or send a second HTTP status. |

The cancellation, deadline and response commitment rules take precedence
over retryable errors. Committing HTTP headers counts even if the client
has yet to receive a token. Execution therefore returns a stream only once it
has the first event.

All attempts share the original deadline. Before every dispatch, recheck
eligibility and available budget coverage. An explicit model stays fixed
unless policy permits substitution. An alias is such a policy. None of its
models may have a wider data policy than the first. A private request stays on approved
local deployments even if every local model fails. Record the policy version
and the reason for each selection or rejection.

## Cleanup and reconciliation

- Release concurrency permits on all exits, before the client can see that the
  answer is complete. Expiry covers a crashed worker.
- Reconcile estimated token consumption with the usage of all attempts. An
  attempt with unknown usage counts as the whole estimate, or as the output it
  streamed if that is more. It counts as nothing if the provider refused it or
  was unavailable before any output. This applies to rate limits, not to money.
- Settle admission even if the client has left or the gateway is shutting down.
  If that fails, try again only while the permit exists. In the end, the
  estimate stands and the permit expires.
- Reserve a conservative maximum cost atomically before billable work.
  Use fixed-precision amounts and versioned prices. Settle each attempt
  idempotently and release only the unused portion of its reservation.
- A failed or cancelled call may still be billable. Retain a conservative
  liability for unknown usage. If settlement fails, keep enough durable
  state for recovery. Bound cleanup separately from the client deadline.
- Correlate structured logs and traces with request and attempt IDs. Keep
  IDs out of metric labels. Exclude credentials, prompts, completions and
  tool payloads from telemetry.

### Worked failure case

A project allows fallback for an alias. Attempt A times out after dispatch
and before any output. Its charge is unknown. If A holds 6 budget units and
the project has 10 total available before A, only 4 remain for attempt B.
A fallback needing 5 must be refused. A fallback needing 3 can proceed if
it passes the other checks. If B consumes 2, release its unused 1 and keep
A's 6 reserved until reconciliation. Replaying B's settlement must leave the
same balance. If the gateway had already sent A's first token to the
client, B would be forbidden regardless of budget.
