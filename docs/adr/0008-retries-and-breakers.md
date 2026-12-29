# ADR 0008 · Reserve attempts for fallbacks and pause failing models

**Status** Accepted

## Context

Phase 4 recovers from provider failures. [ADR 0004](0004-routing-and-fallback.md)
gives execution one deadline and one attempt limit for all retries and
fallbacks, and forbids recovery after output. It leaves open how to spend the
attempts, where chains come from and how to treat a provider that stays down.

## Decision

An alias names an ordered chain of models, set in `SWITCHYARD_FALLBACKS` and
checked at startup. No fallback may have a wider data policy than the first
model, so an alias that starts locally stays local. A model requested by its
ID can be retried but is never replaced.

Every model left in the chain keeps one attempt in reserve, so a chain may not
be longer than the attempt limit. Only a limit of one, which turns recovery
off, is allowed with any chain. Spare attempts
retry the same model with exponential backoff and jitter. If a provider asks
for a longer delay, use another model at once. Without one, wait up to 5
seconds within the deadline, and otherwise return the failure with its
`Retry-After`.

Rejected requests are not repeated anywhere. An error that depends on the
model moves on to the next one. A prompt that is too long counts only where the
provider reports it distinctly, as OpenAI does.

Limit an attempt to 30 seconds only while another model could take over, and to
an equal share of the remaining time if that is less. For a stream, the limit
ends with the first event. Execution returns a stream only once it has that
event, so that every earlier failure can be recovered. An answer that ends for
an unknown reason is such a failure.

Pause a model for 30 seconds after five failures in a row, and at once if the
credentials may not use it. A rejected key or an exhausted account pauses all
of the provider's models. After a pause, one trial request decides what
happens next. The first event of a streamed trial ends the pause. After a
rejected key, so does any reply that shows the key was accepted. The state is
kept in process.

Reaching the attempt limit does not count as a failure. It can only extend a
pause that other failures began.

## Alternatives and consequences

Retrying each model fully before the next would favor the preferred model,
but could use up the attempts before a healthy fallback is reached. Two
attempts and one fallback are the most a chain of two gets by default.

An attempt limit for every request would cut off slow reasoning models that
succeed today, only to start the same work again. A model that hangs without
a fallback therefore uses the whole request timeout.

A model that reasons for a long time looks the same as one that hangs.
Counting the attempt limit would pause healthy models, also for clients that
request them by ID. The price is that a hanging model costs each request the
limit before its fallback is used.

A config file would suit long chains better, but adds a second source of
settings. Counting failures over a time window would react to partial
outages, which failures in a row can miss.

A timed-out attempt can still be billed, so recovery can cost more than one
answer. The limit of three attempts bounds this until budgets exist. Replicas
learn about an outage separately.
