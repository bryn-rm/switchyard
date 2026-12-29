package domain

import (
	"errors"
	"time"
)

// Model describes one upstream model as the gateway serves it.
type Model struct {
	ID, Provider, Upstream string
	Capabilities           Capabilities
	Deployment             Deployment
	DataPolicy             DataPolicy
	// Prices lists rates in order of their effective date.
	Prices []Price
}

// Capabilities are the limits and features available through the gateway. A
// feature stays false until its adapter implements it, even if the model has it.
type Capabilities struct {
	// ContextWindow covers input and output together.
	ContextWindow, MaxOutputTokens int
	Text, ImageInput               bool
	Streaming, Tools               bool
	StructuredOutput, Temperature  bool
	// ForcedTools can require a tool call, StrictTools holds arguments to the
	// schema and SerialTools limits an answer to one call.
	ForcedTools, StrictTools, SerialTools bool
}

// Only keeps the limits and drops features that allowed lacks.
func (c Capabilities) Only(allowed Capabilities) Capabilities {
	c.Text = c.Text && allowed.Text
	c.ImageInput = c.ImageInput && allowed.ImageInput
	c.Streaming = c.Streaming && allowed.Streaming
	c.Tools = c.Tools && allowed.Tools
	c.StructuredOutput = c.StructuredOutput && allowed.StructuredOutput
	c.Temperature = c.Temperature && allowed.Temperature
	c.ForcedTools = c.ForcedTools && allowed.ForcedTools
	c.StrictTools = c.StrictTools && allowed.StrictTools
	c.SerialTools = c.SerialTools && allowed.SerialTools
	return c
}

// Deployment says who runs the model.
type Deployment string

const (
	Local  Deployment = "local"
	Remote Deployment = "remote"
)

// DataPolicy says where prompts and completions may go.
type DataPolicy string

const (
	// LocalOnly data never leaves the gateway's own machine.
	LocalOnly DataPolicy = "local_only"
	// ThirdParty data goes to the provider under the operator's account terms.
	ThirdParty DataPolicy = "third_party"
	// OperatorHosted data goes to another host that the operator chose. The
	// gateway cannot tell who controls it.
	OperatorHosted DataPolicy = "operator_hosted"
)

// Rates are in micro-dollars per million tokens, so $1.25 is 1_250_000.
// Input applies to tokens that were neither read from nor written to a cache.
type Rates struct {
	Input, CacheRead, CacheWrite, Output int64
}

// Price is one version of a model's rates.
type Price struct {
	Version string    // Identifies the source and the day it was checked.
	From    time.Time // Zero for the rates in force when they were checked.
	Rates   Rates
	// Above LongInput input tokens, LongRates apply to the whole request.
	// Zero means that there is no such tier.
	LongInput int
	LongRates Rates
}

// Free prices models that run without a per-token charge.
var Free = []Price{{Version: "no-token-charge"}}

// Validate rejects incomplete metadata before the model is served.
func (m Model) Validate() error {
	c := m.Capabilities
	switch {
	case m.Provider == "" || m.Upstream == "" || m.ID != m.Provider+"/"+m.Upstream:
		return errors.New("model ID must be its provider and upstream ID")
	case !c.Text || c.ContextWindow < 1 || c.MaxOutputTokens < 1 || c.MaxOutputTokens > c.ContextWindow:
		return errors.New("model needs text support and consistent token limits")
	case m.Deployment != Local && m.Deployment != Remote:
		return errors.New("model needs a deployment")
	case m.DataPolicy != LocalOnly && m.DataPolicy != ThirdParty && m.DataPolicy != OperatorHosted:
		return errors.New("model needs a data policy")
	case (m.Deployment == Local) != (m.DataPolicy == LocalOnly):
		return errors.New("only a local deployment keeps data local")
	case len(m.Prices) == 0:
		return errors.New("model needs a price")
	}
	for i, p := range m.Prices {
		if p.Version == "" || (i > 0 && !p.From.After(m.Prices[i-1].From)) {
			return errors.New("prices need a version and ascending effective dates")
		}
		if p.LongInput < 0 || (p.LongInput == 0) != (p.LongRates == Rates{}) {
			return errors.New("long input rates need a threshold")
		}
		for _, r := range []Rates{p.Rates, p.LongRates} {
			if r.Input < 0 || r.CacheRead < 0 || r.CacheWrite < 0 || r.Output < 0 {
				return errors.New("prices must not be negative")
			}
		}
		if m.DataPolicy == ThirdParty && (p.Rates.Input == 0 || p.Rates.CacheRead == 0 || p.Rates.CacheWrite == 0 || p.Rates.Output == 0) {
			return errors.New("third-party models need every rate")
		}
	}
	return nil
}
