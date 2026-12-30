# ADR 0003 · Separate admission state from financial records

**Status** Accepted

## Context

Replicas need to coordinate short-lived request, token and concurrency limits.
A provider may charge for work even if a worker crashes before it observes
the result. Losing a rate counter and losing a financial liability have
different recovery requirements.

## Decision

Use Redis for atomic admission decisions and expiring concurrency permits.
Use PostgreSQL as the financial source of truth for budgets, reservations,
attempts, pricing versions and settlements. Keep database transactions short.
Commit the reservation before calling an upstream and settle separately.
Use durable attempt identities to reconcile interrupted work.

## Alternatives and consequences

Per-process counters would multiply the allowance across replicas. Redis-only
accounting would make financial recovery depend on ephemeral state. A single
PostgreSQL store would reduce operational complexity but couple high-frequency
admission updates to accounting workloads.

Two stores require separate failure handling. When a required check fails,
stop dispatch and release concurrency permits. Keep reservations for any
attempt whose cost remains unknown. A Redis reset cannot erase a PostgreSQL
liability. Spending guarantees depend on conservative bounds and accurate
prices. [ADR 0009](0009-projects-and-admission.md) describes admission and the
first tables. See the [failure example](../architecture/contracts.md#worked-failure-case).
