// Package registry binds public model IDs to a single provider and upstream.
package registry

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"strings"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
)

type entry struct {
	model    domain.Model
	provider providers.Provider
}

// Registry is configured at startup and read-only while serving.
type Registry struct {
	models map[string]entry
}

func New() *Registry { return &Registry{models: make(map[string]entry)} }

func (r *Registry) Register(p providers.Provider, upstream string, local bool, aliases ...string) error {
	caps, err := p.Capabilities(upstream)
	if err != nil {
		return err
	}
	id := p.ID() + "/" + upstream
	model := domain.Model{ID: id, Provider: p.ID(), Upstream: upstream, Capabilities: caps, Local: local}
	names := append([]string{id}, aliases...)
	for i, name := range names {
		if _, exists := r.models[name]; exists || slices.Contains(names[:i], name) || strings.TrimSpace(name) == "" {
			return fmt.Errorf("invalid or duplicate model ID %q", name)
		}
	}
	for _, name := range names {
		r.models[name] = entry{model, p}
	}
	return nil
}

func (r *Registry) Resolve(name string) (domain.Model, error) {
	e, ok := r.models[name]
	if !ok {
		return domain.Model{}, domain.ErrModelNotFound
	}
	return e.model, nil
}

// Complete performs one explicit lookup and one attempt, without fallback.
func (r *Registry) Complete(ctx context.Context, req domain.Request) (*domain.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	e, ok := r.models[req.RequestedModel]
	if !ok {
		return nil, domain.ErrModelNotFound
	}
	if err := e.model.Capabilities.Check(req); err != nil {
		return nil, err
	}
	if req.Stream {
		return nil, domain.ErrUnsupported
	}
	req.Model = e.model
	req.AttemptID = rand.Text()
	return e.provider.Complete(ctx, req)
}
