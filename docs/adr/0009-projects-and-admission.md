# ADR 0009 · Check keys and shared limits on every request

**Status** Accepted

## Context

Phase 5 lets several projects share a gateway that runs as several replicas.
[ADR 0003](0003-state-ownership.md) puts limits in Redis and lasting records in
PostgreSQL. It leaves open how requests are counted, how fast a revoked key
stops working and what happens to a gateway without either service.

## Decision

Projects are optional. A database URL, a Redis URL and an admin key enable them
together, and replace the static key. Without them the gateway needs no service.
With them it still starts when a service is down, but refuses requests until it
is back. The probes ignore both, so that an outage of PostgreSQL does not make an
orchestrator restart every gateway.

Keys have 130 random bits. The database stores their SHA-256 hash and a short
prefix. A slow hash would protect guessable passwords, which these are not.
Every request looks up its key, so revocation and new limits apply at once.

Every project has all three limits. The API has no default and no way to
leave one out. One Lua script checks them together and takes from all or none.
Requests and tokens use buckets that hold one minute's allowance and refill
steadily. Permits are entries that expire shortly after the request's
deadline, so they need no renewal. Redis's clock is the only one used.

Count a request once. Estimate its tokens at four bytes each plus the output
limit, or 1,000 without one. Afterwards charge what all attempts used. The
bucket can go below zero, which holds the average to the limit.

A Redis command whose reply was lost may have run, or may still run after a
stall. Never repeat it as it was. For a few seconds, the gateway instead tries
in the background to settle the request on the condition that its permit still
exists, which can succeed only once. After that, the permit expires. A bucket
remembers the limits it was filled under, so that a request that began before
they changed does not bring the old ones back.

Record requests, attempts and usage in one transaction after the answer.
Records may use at most half of the database connections, since the lookup of
keys must go on when writes stall. A forced shutdown cancels the requests
still running and waits for them to settle and be recorded.
A foreign key ties each request to a key of the same project.

pgx, sqlc, Goose and go-redis are the first Go dependencies. Migrations run as a
separate command, so replicas do not need the right to change tables.

## Alternatives and consequences

Caching keys would save a query for each request, but a revoked key would work
until the entry expires. The query makes PostgreSQL part of every request, not
only of accounting. Phase 8 will measure its cost.

Fixed windows are simpler than buckets, but allow twice the limit around a
window's edge. A bucket allows this too after a quiet minute, but then slows to
the refill rate. A log of all requests would be exact and use more memory.

Reserving a model's maximum output would stop most projects after one request.
The assumed 1,000 tokens let several long answers start together and overrun
the limit once. Budgets need a stricter bound.

An interrupted stream has no reported usage. Counting its text prevents clients
from avoiding the token limit by leaving before the end. Hidden reasoning is
not visible in a stream, so only the estimate covers it.

Restarting Redis fills all buckets and forgets all permits. This briefly admits
more than the limits, but loses no money, which PostgreSQL will track.

Records are lost if a gateway crashes, or if PostgreSQL fails while an answer is
under way. This is acceptable for history but not for spending. Phase 6 must
write its reservation before the provider call.

Budgets and routing policies have no tables yet, since nothing would enforce
them. Circuit breakers stay shared by all projects of a replica.
