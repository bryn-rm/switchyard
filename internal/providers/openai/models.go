package openai

import (
	"maps"
	"slices"

	"github.com/bryn-rm/switchyard/internal/domain"
)

// Checked against the model and pricing pages at developers.openai.com. These
// models accept temperature only with reasoning turned off, which the gateway
// never requests, so it counts as unsupported.
const priceVersion = "openai-2026-12-23"

var features = domain.Capabilities{
	ContextWindow: 1_050_000, MaxOutputTokens: 128_000,
	Text: true, ImageInput: true, Streaming: true, Tools: true, StructuredOutput: true,
	ForcedTools: true, StrictTools: true, SerialTools: true,
}

// Above 272K input tokens the long rates apply to the whole request.
const longInput = 272_000

var prices = map[string]domain.Price{
	"gpt-6.3-astra": {
		Rates:     domain.Rates{Input: 8_000_000, CacheRead: 400_000, CacheWrite: 10_000_000, Output: 40_000_000},
		LongRates: domain.Rates{Input: 16_000_000, CacheRead: 800_000, CacheWrite: 20_000_000, Output: 60_000_000},
	},
	"gpt-6.2-sol": {
		Rates:     domain.Rates{Input: 2_000_000, CacheRead: 100_000, CacheWrite: 2_500_000, Output: 10_000_000},
		LongRates: domain.Rates{Input: 4_000_000, CacheRead: 200_000, CacheWrite: 5_000_000, Output: 15_000_000},
	},
	"gpt-6.1-terra": {
		Rates:     domain.Rates{Input: 1_000_000, CacheRead: 50_000, CacheWrite: 1_250_000, Output: 5_000_000},
		LongRates: domain.Rates{Input: 2_000_000, CacheRead: 100_000, CacheWrite: 2_500_000, Output: 7_500_000},
	},
	"gpt-6-luna": {
		Rates:     domain.Rates{Input: 100_000, CacheRead: 10_000, CacheWrite: 125_000, Output: 500_000},
		LongRates: domain.Rates{Input: 200_000, CacheRead: 20_000, CacheWrite: 250_000, Output: 750_000},
	},
}

// Models lists the supported upstream IDs.
func Models() []string { return slices.Sorted(maps.Keys(prices)) }

func (*Provider) Model(upstream string) (domain.Model, error) {
	price, ok := prices[upstream]
	if !ok {
		return domain.Model{}, domain.ErrModelNotFound
	}
	price.Version, price.LongInput = priceVersion, longInput
	return domain.Model{
		ID: id + "/" + upstream, Provider: id, Upstream: upstream,
		Capabilities: features.Only(implemented),
		Deployment:   domain.Remote,
		DataPolicy:   domain.ThirdParty,
		Prices:       []domain.Price{price},
	}, nil
}
