package providers

import (
	"context"

	"github.com/bryn-rm/switchyard/internal/domain"
)

// Provider handles one attempt. Model describes an upstream model ID without
// contacting the provider, reporting only features the adapter can deliver.
// Failures must be a domain.RequestError, a *domain.ProviderError or the
// context's error. Every implementation must pass the providertest suite.
type Provider interface {
	ID() string
	Model(upstream string) (domain.Model, error)
	Complete(context.Context, domain.Request) (*domain.Response, error)
	Stream(context.Context, domain.Request) (Stream, error)
}

type Stream interface {
	Next(context.Context) (domain.StreamEvent, error)
	Close() error
}

// Check rejects a request that p cannot serve, before any upstream call. Every
// adapter starts Complete with it, so that a caller cannot skip the checks.
func Check(ctx context.Context, p Provider, r domain.Request) (domain.Model, error) {
	if err := ctx.Err(); err != nil {
		return domain.Model{}, err
	}
	model, err := p.Model(r.Model.Upstream)
	if err != nil {
		return domain.Model{}, err
	}
	if err := r.Validate(); err != nil {
		return domain.Model{}, err
	}
	return model, model.Capabilities.Check(r)
}
