// Package registry binds public model IDs to a single provider and upstream.
package registry

import (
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

// Resolve looks up an exact model ID or alias without contacting the provider.
func (r *Registry) Resolve(name string) (domain.Model, providers.Provider, error) {
	e, ok := r.models[name]
	if !ok {
		return domain.Model{}, nil, domain.ErrModelNotFound
	}
	return e.model, e.provider, nil
}

// Models maps every public name, including aliases, to its model.
func (r *Registry) Models() map[string]domain.Model {
	models := make(map[string]domain.Model, len(r.models))
	for name, e := range r.models {
		models[name] = e.model
	}
	return models
}
