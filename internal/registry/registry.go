// Package registry binds public model names to the models that may serve them.
package registry

import (
	"fmt"
	"slices"
	"strings"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
)

// Registry is configured at startup and read-only while serving.
type Registry struct {
	names map[string][]providers.Candidate
}

func New() *Registry { return &Registry{names: make(map[string][]providers.Candidate)} }

// Register adds one of the provider's models under its ID.
func (r *Registry) Register(p providers.Provider, upstream string) error {
	model, err := p.Model(upstream)
	if err != nil {
		return fmt.Errorf("register %s/%s: %w", p.ID(), upstream, err)
	}
	if err := model.Validate(); err != nil {
		return fmt.Errorf("register %s/%s: %w", p.ID(), upstream, err)
	}
	return r.add(model.ID, []providers.Candidate{{Model: model, Provider: p}})
}

// Alias names a chain of registered models. The first is preferred and the
// others are its fallbacks. No fallback may send prompts further away than the
// first model does.
func (r *Registry) Alias(name string, ids ...string) error {
	var chain []providers.Candidate
	for i, id := range ids {
		c := r.names[id]
		if len(c) != 1 || c[0].Model.ID != id {
			return fmt.Errorf("alias %q: unknown model %q, or its provider is not configured", name, id)
		}
		if slices.Contains(ids[:i], id) {
			return fmt.Errorf("alias %q: %q is repeated", name, id)
		}
		chain = append(chain, c[0])
		if reach(c[0].Model.DataPolicy) > reach(chain[0].Model.DataPolicy) {
			return fmt.Errorf("alias %q: %q is %s, but falls back from a %s model", name, id, c[0].Model.DataPolicy, chain[0].Model.DataPolicy)
		}
	}
	if len(chain) == 0 {
		return fmt.Errorf("alias %q: no models", name)
	}
	return r.add(name, chain)
}

func (r *Registry) add(name string, chain []providers.Candidate) error {
	if _, exists := r.names[name]; exists || strings.TrimSpace(name) == "" {
		return fmt.Errorf("invalid or duplicate model name %q", name)
	}
	r.names[name] = chain
	return nil
}

// reach orders data policies by how far a prompt travels.
func reach(p domain.DataPolicy) int {
	switch p {
	case domain.LocalOnly:
		return 0
	case domain.OperatorHosted:
		return 1
	}
	return 2
}

// Resolve returns the models for an exact ID or alias, in order of preference
// and without contacting a provider. An ID has only itself.
func (r *Registry) Resolve(name string) ([]providers.Candidate, error) {
	chain, ok := r.names[name]
	if !ok {
		return nil, domain.ErrModelNotFound
	}
	return slices.Clone(chain), nil
}

// Models maps every public name to its model, or to the first of its chain.
func (r *Registry) Models() map[string]domain.Model {
	models := make(map[string]domain.Model, len(r.names))
	for name, chain := range r.names {
		models[name] = chain[0].Model
	}
	return models
}
