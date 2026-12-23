package providers

import (
	"context"

	"github.com/bryn-rm/switchyard/internal/domain"
)

// Provider handles one attempt. Capabilities takes the upstream model ID.
// Failures must be a domain.RequestError, a *domain.ProviderError or the
// context's error. Every implementation must pass the providertest suite.
type Provider interface {
	ID() string
	Capabilities(model string) (domain.Capabilities, error)
	Complete(context.Context, domain.Request) (*domain.Response, error)
	Stream(context.Context, domain.Request) (Stream, error)
}

type Stream interface {
	Next(context.Context) (domain.StreamEvent, error)
	Close() error
}
