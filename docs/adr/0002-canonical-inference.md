# ADR 0002 · Separate the public API from the inference model

**Status** Accepted

## Context

Clients need an OpenAI-compatible chat completions surface. Providers differ
in how they represent messages, capabilities, tool calls, usage and errors.
Those differences must remain visible where they affect request semantics.

## Decision

Define provider-independent Go values for the [inference contracts](../architecture/contracts.md).
Translate the public wire format at HTTP ingress and each upstream format
inside its adapter. Build the gateway's own provider boundary. Implement a
deterministic mock first and apply the same contract tests to real adapters
using offline fixtures. Reject required features that a model cannot honor.

## Alternatives and consequences

Sharing one vendor's SDK types throughout the gateway would couple policy
and accounting to that vendor's representation. Delegating execution to an
external gateway would move control of attempts and usage outside Switchyard.
Owning both translations adds mapping and compatibility tests. In return,
new adapters can be tested without changing HTTP handlers, and SDK
compatibility can be tested independently of live credentials.
