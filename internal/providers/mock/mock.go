// Package mock provides deterministic offline inference for contract tests.
package mock

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
)

type Provider struct {
	Latency time.Duration
}

// RetryAfter is the delay reported by the rate-limit model.
const RetryAfter = 2 * time.Second

// Each failure model accepts valid requests and then fails the same way.
var failures = map[string]domain.ProviderError{
	"error":        {Kind: domain.Unavailable, Retryable: true},
	"rate-limit":   {Kind: domain.RateLimited, Retryable: true, RetryAfter: RetryAfter},
	"timeout":      {Kind: domain.Timeout, Retryable: true},
	"malformed":    {Kind: domain.UpstreamFailure},
	"unauthorized": {Kind: domain.AuthFailed},
	"rejected":     {Kind: domain.Rejected},
}

// FailureModels lists the upstream IDs that simulate provider failures.
func FailureModels() []string { return slices.Sorted(maps.Keys(failures)) }

func (Provider) ID() string { return "mock" }

func (Provider) Capabilities(model string) (domain.Capabilities, error) {
	if _, fails := failures[model]; model != "chat" && !fails {
		return domain.Capabilities{}, domain.ErrModelNotFound
	}
	return domain.Capabilities{Text: true, ContextWindow: 4096, MaxOutputTokens: 1024}, nil
}

func (Provider) Stream(context.Context, domain.Request) (providers.Stream, error) {
	return nil, domain.ErrUnsupported
}

func (p Provider) Complete(ctx context.Context, r domain.Request) (*domain.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	caps, err := p.Capabilities(r.Model.Upstream)
	if err != nil {
		return nil, err
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	if err := caps.Check(r); err != nil {
		return nil, err
	}

	// One whitespace-delimited word counts as one mock token.
	input := 0
	for _, m := range r.Messages {
		for _, block := range m.Content {
			for range strings.FieldsSeq(block.Text) {
				input++
				if input >= caps.ContextWindow {
					return nil, domain.ErrContextLength
				}
			}
		}
	}
	words := []string{"Mock", "response"}
	limit := len(words)
	if r.MaxTokens != nil {
		limit = *r.MaxTokens
	}
	if input+limit > caps.ContextWindow {
		return nil, domain.ErrContextLength
	}

	if p.Latency > 0 {
		timer := time.NewTimer(p.Latency)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	if failure, ok := failures[r.Model.Upstream]; ok {
		return nil, &failure
	}
	finish := domain.Stop
	if limit < len(words) {
		words = words[:limit]
		finish = domain.Length
	}
	return &domain.Response{
		Model: r.Model.ID,
		Choices: []domain.Choice{{
			Message:      domain.Message{Role: domain.Assistant, Content: []domain.ContentBlock{{Type: "text", Text: strings.Join(words, " ")}}},
			FinishReason: finish,
		}},
		Usage: domain.Usage{Input: input, Output: len(words), Total: input + len(words), Source: domain.Estimated},
	}, nil
}
