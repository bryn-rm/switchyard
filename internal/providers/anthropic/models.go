package anthropic

import (
	"maps"
	"slices"

	"github.com/bryn-rm/switchyard/internal/domain"
)

// Checked against the model and pricing pages at platform.claude.com. The API
// version in use rejects temperature on every model. CacheWrite is the rate for
// the default five-minute cache.
const priceVersion = "anthropic-2026-12-23"

var features = domain.Capabilities{
	ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
	Text: true, ImageInput: true, Streaming: true, Tools: true, StructuredOutput: true,
	StrictTools: true, SerialTools: true,
}

var prices = map[string]domain.Price{
	"claude-fable-5-2":  {Rates: domain.Rates{Input: 8_000_000, CacheRead: 200_000, CacheWrite: 10_000_000, Output: 40_000_000}},
	"claude-opus-5-6":   {Rates: domain.Rates{Input: 4_000_000, CacheRead: 200_000, CacheWrite: 5_000_000, Output: 20_000_000}},
	"claude-sonnet-5-6": {Rates: domain.Rates{Input: 2_000_000, CacheRead: 100_000, CacheWrite: 2_500_000, Output: 10_000_000}},
	"claude-haiku-5-5": {
		Rates:     domain.Rates{Input: 100_000, CacheRead: 10_000, CacheWrite: 125_000, Output: 500_000},
		LongInput: 100_000,
		LongRates: domain.Rates{Input: 500_000, CacheRead: 50_000, CacheWrite: 625_000, Output: 2_500_000},
	},
}

// forcedTools names the models that accept a required or named tool.
var forcedTools = map[string]bool{"claude-haiku-5-5": true}

// Models lists the supported upstream IDs.
func Models() []string { return slices.Sorted(maps.Keys(prices)) }

func (*Provider) Model(upstream string) (domain.Model, error) {
	price, ok := prices[upstream]
	if !ok {
		return domain.Model{}, domain.ErrModelNotFound
	}
	price.Version = priceVersion
	caps := features
	caps.ForcedTools = forcedTools[upstream]
	return domain.Model{
		ID: id + "/" + upstream, Provider: id, Upstream: upstream,
		Capabilities: caps.Only(implemented),
		Deployment:   domain.Remote,
		DataPolicy:   domain.ThirdParty,
		Prices:       []domain.Price{price},
	}, nil
}
