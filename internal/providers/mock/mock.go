// Package mock provides deterministic offline inference for contract tests.
package mock

import (
	"context"
	"fmt"
	"io"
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
	"interrupted":  {Kind: domain.Unavailable, Retryable: true},
}

// interrupted streams its first word before it fails.
const interrupted = "interrupted"

// FailureModels lists the upstream IDs that simulate provider failures.
func FailureModels() []string { return slices.Sorted(maps.Keys(failures)) }

func (Provider) ID() string { return "mock" }

func (Provider) Model(upstream string) (domain.Model, error) {
	if _, fails := failures[upstream]; upstream != "chat" && !fails {
		return domain.Model{}, domain.ErrModelNotFound
	}
	return domain.Model{
		ID: "mock/" + upstream, Provider: "mock", Upstream: upstream,
		Capabilities: domain.Capabilities{
			ContextWindow: 4096, MaxOutputTokens: 1024, Text: true, Temperature: true,
			Streaming: true, Tools: true, ForcedTools: true, SerialTools: true,
		},
		Deployment: domain.Local,
		DataPolicy: domain.LocalOnly,
		Prices:     domain.Free,
	}, nil
}

// Stream sends the same answer as Complete, one word or half of a tool call's
// arguments at a time, with the latency before each.
func (p Provider) Stream(ctx context.Context, r domain.Request) (domain.Stream, error) {
	resp, err := p.answer(ctx, r)
	if err != nil {
		return nil, err
	}
	s := &stream{ctx: ctx, latency: p.Latency}
	choice := resp.Choices[0]
	for _, b := range choice.Message.Content {
		for word := range strings.SplitAfterSeq(b.Text, " ") {
			s.events = append(s.events, domain.StreamEvent{Text: word})
		}
	}
	for i, c := range choice.Message.ToolCalls {
		half := len(c.Arguments) / 2
		s.events = append(s.events,
			domain.StreamEvent{ToolCall: &domain.ToolCallDelta{Index: i, ID: c.ID, Name: c.Name}},
			domain.StreamEvent{ToolCall: &domain.ToolCallDelta{Index: i, Arguments: c.Arguments[:half]}},
			domain.StreamEvent{ToolCall: &domain.ToolCallDelta{Index: i, Arguments: c.Arguments[half:]}})
	}
	s.events = append(s.events, domain.StreamEvent{Finish: &domain.Finish{Reason: choice.FinishReason, Usage: resp.Usage}})
	if failure, ok := failures[r.Model.Upstream]; ok {
		if r.Model.Upstream != interrupted {
			if err := wait(ctx, p.Latency); err != nil {
				return nil, err
			}
			return nil, &failure
		}
		s.events, s.failure = s.events[:1], &failure
	}
	return s, nil
}

type stream struct {
	ctx     context.Context
	latency time.Duration
	events  []domain.StreamEvent
	failure error
}

func (s *stream) Next() (domain.StreamEvent, error) {
	if len(s.events) == 0 {
		if s.failure != nil {
			return domain.StreamEvent{}, s.failure
		}
		return domain.StreamEvent{}, io.EOF
	}
	if err := wait(s.ctx, s.latency); err != nil {
		return domain.StreamEvent{}, err
	}
	e := s.events[0]
	s.events = s.events[1:]
	return e, nil
}

func (*stream) Close() error { return nil }

func wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

func (p Provider) Complete(ctx context.Context, r domain.Request) (*domain.Response, error) {
	resp, err := p.answer(ctx, r)
	if err != nil {
		return nil, err
	}
	if err := wait(ctx, p.Latency); err != nil {
		return nil, err
	}
	if failure, ok := failures[r.Model.Upstream]; ok {
		return nil, &failure
	}
	return resp, nil
}

// answer calls every offered tool when the user spoke last, and otherwise
// replies with fixed text.
func (p Provider) answer(ctx context.Context, r domain.Request) (*domain.Response, error) {
	model, err := providers.Check(ctx, p, r)
	if err != nil {
		return nil, err
	}
	caps := model.Capabilities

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

	if calls := toolCalls(r); len(calls) > 0 {
		return &domain.Response{
			Model:   r.Model.ID,
			Choices: []domain.Choice{{Message: domain.Message{Role: domain.Assistant, ToolCalls: calls}, FinishReason: domain.ToolCalls}},
			Usage:   domain.Usage{Input: input, Output: len(calls), Total: input + len(calls), Source: domain.Estimated},
		}, nil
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

func toolCalls(r domain.Request) []domain.ToolCall {
	choice := r.ToolChoice
	if choice.Mode == domain.ToolsNone || choice.Mode == domain.ToolsAuto && r.Messages[len(r.Messages)-1].Role != domain.User {
		return nil
	}
	var calls []domain.ToolCall
	for _, t := range r.Tools {
		if choice.Mode == domain.ToolNamed && t.Name != choice.Name || r.SerialTools && len(calls) == 1 {
			continue
		}
		id := fmt.Sprintf("call_%d_%d", len(r.Messages), len(calls))
		calls = append(calls, domain.ToolCall{ID: id, Name: t.Name, Arguments: `{"mock":"argument"}`})
	}
	return calls
}
