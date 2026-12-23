# Working on Switchyard

## Phase workflow

- Inspect the working tree, applicable build plan and local toolchain before editing. Preserve unrelated changes.
- Implement only the requested phase. Treat future milestones as context. Stop for review after the phase audit.
- Review the [architecture and decisions](docs/architecture/README.md) and [inference contracts](docs/architecture/contracts.md) before changing component boundaries. Update affected contracts and record changes to architectural decisions in `docs/adr`.
- Keep gateway startup, probes and Go unit tests independent of local Compose services. vLLM is deferred.
- Finish with changed files, commands and results, design decisions, limitations and recommended next steps. Distinguish local checks from hosted CI results.
- Do not commit or push unless explicitly requested.

## Engineering principles

- Keep process wiring in `cmd/gateway` and implementation packages in `internal`. Prefer the Go standard library. Introduce packages and interfaces only for concrete needs.
- Keep HTTP handling provider independent. Propagate cancellation, bound waits and handle errors explicitly.
- Validate configuration at startup. Use structured logs and keep credentials, prompts and sensitive payloads out of logs, fixtures and version control.
- Run every provider adapter through `internal/providers/providertest` with offline fixtures.
- Test behavior and failure paths. Keep tests deterministic, offline and independent of provider credentials.
- For infrastructure changes, verify `make infra-up`, `make infra-status` and `make infra-down` in an isolated Compose project. Preserve existing volumes and local credentials.
- Update the README and environment example when startup or configuration changes. Run `make fmt`, `make vet`, `make test`, `make race` and `make build`. Review the diff and report any checks that could not run.
