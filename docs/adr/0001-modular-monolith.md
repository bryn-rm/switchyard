# ADR 0001 · Start with a modular Go monolith

**Status** Accepted

## Context

A single inference request crosses several policy and execution boundaries.
The first working path needs to run offline against a mock. There is no
measured need to deploy or scale each stage independently.

## Decision

Run the data plane and future management API in one Go application. Use
`net/http` for ingress, `cmd/gateway` for process wiring and `internal` for
implementation. Keep management authorization separate. Pass request
contexts through the call chain and use direct Go calls between components.

## Alternatives and consequences

Separate services would allow independent scaling but introduce network
failure modes and distributed deployment before the boundaries stabilize.
One process simplifies cancellation, local tests and deployment. It also
shares resources and failure impact. Revisit isolation if management traffic
interferes with inference or a component needs independent scaling.

See the [ownership boundaries](../architecture/README.md).
