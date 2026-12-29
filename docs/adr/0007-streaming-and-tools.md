# ADR 0007 · Stream checked events and transport tool calls

**Status** Accepted

## Context

Phase 3 adds streaming and tool calls. Providers differ in framing, in how
they split tool arguments and in when they report usage and reasoning state.
Once a client has received output, an HTTP status can no longer report a
failure. This extends the [canonical contract](0002-canonical-inference.md)
and settles how the [provider state](0005-opaque-provider-state.md) of a
streamed answer reaches the client.

## Decision

A stream is pulled one event at a time: text, a tool call fragment, or one
final outcome with the finish reason, usage and provider data. Only the
outcome makes an answer complete. Execution checks the order of events from
every adapter and treats a violation as an upstream failure.

Nothing runs ahead of the reader. A slow client therefore slows the provider.
A client that accepts nothing for 10 seconds is disconnected. One upstream
event is limited to 16 MiB. The Anthropic, Gemini and Ollama adapters collect
the stream to build provider data, so there the same limit applies to all
events together. It counts the raw JSON, which can be many times larger than
the text, and a longer answer fails. OpenAI repeats the whole response in its
last event, so only the limit for one event applies.

Send the HTTP status with the first event. Earlier failures keep their normal
status. Later ones are sent as an `error` event, without the closing `[DONE]`.
Send `provider_data` whole, in the last delta.

Transport tool calls without running them or checking arguments against the
schema. Describe forced choice, strict schemas and serial calls as separate
model capabilities, and reject a request that the model cannot honor. Reject
a history in which calls and results do not match.

When Gemini receives a function call without its signature, send the
placeholder that Google documents for this case.

## Alternatives and consequences

A goroutine and channel per stream would allow reading ahead, but would add
buffering and another way to leak. Without one, the gateway cannot send
keep-alive comments while a model reasons, and a proxy with a short idle
timeout may close a quiet connection.

Committing the status before calling the provider would give the client
headers sooner, but would turn every rate limit into a stream error and rule
out later fallback.

Dropping an unsupported tool choice would suit more clients, but an agent
that relies on it would misbehave without an error. Most current Claude
models reject forced choice, so those requests return 400.

Clients that assemble streams by hand must copy `provider_data` themselves.
Those that do not continue without earlier reasoning.
