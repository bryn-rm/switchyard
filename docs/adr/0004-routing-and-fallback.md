# ADR 0004 · Enforce eligibility on every attempt

**Status** Accepted

## Context

A client may select an exact model or delegate selection through an alias.
A fallback can change where data goes, how much it costs and what capabilities
are available. Partial output is already visible to the client.

## Decision

Apply project permissions, privacy, capabilities, health and budget constraints
before ranking candidates. Apply the same constraints to alternative attempts.
Only explicit policy may permit substitution of an explicitly named model.
Keep private inference on approved local deployments.

Execution owns retries and fallback under one deadline and attempt limit.
Once the HTTP response is committed, stop transparent recovery. Preserve the
identity and outcome of every attempt, including unsuccessful calls.

## Alternatives and consequences

Adapter-local retries would hide latency and potential charges. Automatically
choosing any healthy model could cross a privacy boundary. Central checks
may reject a request despite available capacity elsewhere. They make that
rejection explainable and prevent mixed-provider output within a stream.

[ADR 0008](0008-retries-and-breakers.md) sets the retry order and limits.
See the [failure and retry rules](../architecture/contracts.md#failure-and-retry-rules).
