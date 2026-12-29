# ADR 0006 · Write small HTTP adapters with a checked model catalog

**Status** Accepted

## Context

Phase 2 connects four providers with different message formats, errors and
usage rules. The gateway must reject unsupported requests before dispatch,
own every retry and keep prompts and keys out of its logs. Model limits,
features and prices change often, and providers publish them in documentation
more completely than in their APIs.

## Decision

Call each provider's HTTP API directly through one shared client. It bounds
bodies, follows no redirects, never retries and reports failures without any
upstream text.

Use OpenAI's Responses API instead of chat completions. Several current
models support tools only there, and it returns the encrypted reasoning that
later turns need. Ask OpenAI and Gemini not to store requests.

Keep each hosted provider's models in a catalog in code, checked against the
provider's documentation on a recorded date. Offer only the features that the
adapter implements. Reject `temperature` where the model rejects or ignores
it, and system messages where the API has no equivalent position.

Enable a provider only through explicit `SWITCHYARD_` variables, and require
a gateway key beside any provider key. For Ollama the operator names the
models. Treat them as local only on a loopback address, and check before each
prompt that the server runs the model itself.

## Alternatives and consequences

The official SDKs would track API changes, but they retry by default, add
dependencies and have error text that can include request content. Direct
calls mean that we maintain the request and response types.

Reading models from provider APIs at startup would find new ones, but would
make startup depend on the network and still lack prices. A code catalog
needs a release for each new model or price. An outdated entry can cause
upstream rejections or wrong cost records, so opt-in live tests and price
versions matter.

Dropping an unsupported `temperature` would suit more clients but hide a
change in behavior. The Ollama check adds a small request to each completion.
An Ollama server on another host is never treated as local, even if the
operator controls it. Revisit that when private routing arrives.
