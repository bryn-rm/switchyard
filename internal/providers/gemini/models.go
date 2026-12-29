package gemini

import (
	"maps"
	"slices"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
)

// Checked against the model and pricing pages at ai.google.dev. These models
// silently ignore temperature, so it counts as unsupported. The output limit is
// the one for a single synchronous request.
var features = domain.Capabilities{
	ContextWindow: 1_048_576, MaxOutputTokens: 65_536,
	Text: true, ImageInput: true, Streaming: true, Tools: true, StructuredOutput: true, ForcedTools: true,
}

var rates = map[string]domain.Rates{
	"gemini-4-carbon":   {Input: 4_000_000, CacheRead: 200_000, CacheWrite: 4_000_000, Output: 20_000_000},
	"gemini-4-neon":     {Input: 3_000_000, CacheRead: 150_000, CacheWrite: 3_000_000, Output: 15_000_000},
	"gemini-helium":     {Input: 1_500_000, CacheRead: 75_000, CacheWrite: 1_500_000, Output: 7_500_000},
	"gemini-4-hydrogen": {Input: 1_500_000, CacheRead: 75_000, CacheWrite: 1_500_000, Output: 7_500_000},
}

// Google has announced that cache writes will cost 1.25 times the input rate.
var cacheWritesCharged = time.Date(2027, time.January, 12, 0, 0, 0, 0, time.UTC)

func prices(now domain.Rates) []domain.Price {
	later := now
	later.CacheWrite = now.Input / 4 * 5
	return []domain.Price{
		{Version: "gemini-2026-12-23", Rates: now},
		{Version: "gemini-2027-01-12", From: cacheWritesCharged, Rates: later},
	}
}

// Models lists the supported upstream IDs.
func Models() []string { return slices.Sorted(maps.Keys(rates)) }

func (*Provider) Model(upstream string) (domain.Model, error) {
	r, ok := rates[upstream]
	if !ok {
		return domain.Model{}, domain.ErrModelNotFound
	}
	return domain.Model{
		ID: id + "/" + upstream, Provider: id, Upstream: upstream,
		Capabilities: features.Only(implemented),
		Deployment:   domain.Remote,
		DataPolicy:   domain.ThirdParty,
		Prices:       prices(r),
	}, nil
}
