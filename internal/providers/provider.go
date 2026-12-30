// Package providers defines the contract between the gateway and its model
// providers. Each adapter is a package below it.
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
	// Stream starts a streamed answer. The context governs its whole life.
	Stream(context.Context, domain.Request) (domain.Stream, error)
}

// Candidate is a model that may serve a request, with its provider.
type Candidate struct {
	Model    domain.Model
	Provider Provider
}

// Check rejects a request that p cannot serve, before any upstream call. Every
// adapter starts Complete and Stream with it, so that a caller cannot skip the checks.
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
