# ADR 0005 · Carry opaque provider state through the public API

**Status** Accepted

## Context

Some providers return state that they need back on later turns. Claude's
signed thinking blocks must accompany tool results unchanged and in order.
OpenAI chat completions has no field for them. Dropping them loses reasoning,
and altering them can make the provider reject the request. This extends the
[canonical inference contract](0002-canonical-inference.md).

## Decision

Attach optional provider data to a canonical assistant message. It names its
provider and holds that provider's own form of the whole message. Expose it
as `provider_data` on assistant messages in responses and requests. Execution
removes data belonging to other providers before each attempt, without
changing the original request. Adapters replay their own data and otherwise
build the message from canonical content.

## Alternatives and consequences

Storing the state in the gateway would work with clients that drop unknown
fields, but would add retention, expiry and shared storage to every
conversation. Typed thinking blocks would leak one provider's design into the
domain and still lose the order of text, reasoning and tool calls.

Clients that rebuild messages by hand lose this state and continue without
earlier reasoning. The field repeats visible content, which increases request
size. Its contents come from the client, so adapters must treat them as
untrusted input. [ADR 0007](0007-streaming-and-tools.md) covers
delivery in streams.
