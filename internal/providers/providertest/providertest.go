// Package providertest holds the contract tests that every provider adapter
// must pass. Adapters supply offline fixtures for each scenario.
package providertest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
)

// Scenario names the upstream behavior a fixture must reproduce.
type Scenario string

const (
	Success      Scenario = "success"      // Answers with text and stops normally.
	Truncated    Scenario = "truncated"    // Reaches the output limit (one token requested).
	RateLimited  Scenario = "rate limited" // Asks the caller to wait for RetryAfter.
	Unavailable  Scenario = "unavailable"
	Timeout      Scenario = "timeout" // The upstream itself reports a timeout.
	Malformed    Scenario = "malformed"
	Unauthorized Scenario = "unauthorized"
	Rejected     Scenario = "rejected"
	Hang         Scenario = "hang" // Never answers. A stream first sends some text.

	// Calls Tool twice, for the requests made by ToolRequest.
	CallsTools Scenario = "tool calls"
	// Only for streams. The connection closes after some text.
	CutShort Scenario = "cut short"
)

// RetryAfter is the delay a RateLimited fixture must report.
const RetryAfter = 2 * time.Second

// Fixture returns a provider reproducing the scenario and the upstream model
// ID to call. Register cleanup with t.
type Fixture func(t *testing.T, s Scenario) (providers.Provider, string)

var answers = map[Scenario]domain.FinishReason{Success: domain.Stop, Truncated: domain.Length}

var failures = map[Scenario]domain.ProviderError{
	RateLimited:  {Kind: domain.RateLimited, Retryable: true, RetryAfter: RetryAfter},
	Unavailable:  {Kind: domain.Unavailable, Retryable: true},
	Timeout:      {Kind: domain.Timeout, Retryable: true},
	Malformed:    {Kind: domain.UpstreamFailure},
	Unauthorized: {Kind: domain.AuthFailed},
	Rejected:     {Kind: domain.Rejected},
}

// Run checks the non-streaming provider contract.
func Run(t *testing.T, fixture Fixture) {
	t.Run("identity", func(t *testing.T) { testIdentity(t, fixture) })
	for scenario, finish := range answers {
		t.Run(string(scenario), func(t *testing.T) { testAnswer(t, fixture, scenario, finish) })
	}
	t.Run(string(CallsTools), func(t *testing.T) { testToolCalls(t, fixture) })
	for scenario, want := range failures {
		t.Run(string(scenario), func(t *testing.T) {
			p, model := fixture(t, scenario)
			resp, err := p.Complete(t.Context(), Request(t, p, model))
			if resp != nil {
				t.Errorf("a response as well: %+v", resp)
			}
			checkFailure(t, err, want)
		})
	}
	t.Run("unsupported features", func(t *testing.T) { testUnsupported(t, fixture) })
	testCancellation(t, fixture)
}

func testIdentity(t *testing.T, fixture Fixture) {
	p, model := fixture(t, Success)
	if p.ID() == "" || strings.Contains(p.ID(), "/") {
		t.Errorf("invalid provider ID %q", p.ID())
	}
	m, err := p.Model(model)
	if err != nil || m.Validate() != nil || m.Provider != p.ID() || m.Upstream != model {
		t.Errorf("model: %+v, %v, %v", m, err, m.Validate())
	}
	if _, err := p.Model("no-such-model"); !errors.Is(err, domain.ErrModelNotFound) {
		t.Errorf("unknown model: %v", err)
	}
}

func testAnswer(t *testing.T, fixture Fixture, scenario Scenario, finish domain.FinishReason) {
	p, model := fixture(t, scenario)
	req := Request(t, p, model)
	if scenario == Truncated {
		one := 1
		req.MaxTokens = &one
	}
	resp, err := p.Complete(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Model != req.Model.ID {
		t.Errorf("model %q, want the resolved ID %q", resp.Model, req.Model.ID)
	}
	if len(resp.Choices) != 1 || resp.Choices[0].Message.Role != domain.Assistant || resp.Choices[0].FinishReason != finish {
		t.Errorf("choices: %+v", resp.Choices)
	}
	if resp.Usage.Validate() != nil || resp.Usage.Source == domain.UsageUnknown {
		t.Errorf("usage: %+v", resp.Usage)
	}
	if d := resp.Choices[0].Message.ProviderData; d != nil && d.Provider != p.ID() {
		t.Errorf("provider data labelled %q", d.Provider)
	}
}

func testToolCalls(t *testing.T, fixture Fixture) {
	p, model := fixture(t, CallsTools)
	r := ToolRequest(t, p, model)
	resp, err := p.Complete(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	checkToolCalls(t, resp.Choices[0].Message, resp.Choices[0].FinishReason)
	answerTools(&r, resp.Choices[0].Message)
	if _, err := p.Complete(t.Context(), r); err != nil {
		t.Errorf("returning the results: %v", err)
	}
}

func testUnsupported(t *testing.T, fixture Fixture) {
	p, model := fixture(t, Success)
	req := Request(t, p, model)
	if !req.Model.Capabilities.Streaming {
		if s, err := p.Stream(t.Context(), req); s != nil || !errors.Is(err, domain.ErrUnsupported) {
			t.Errorf("stream: %v, %v", s, err)
		}
	}
	if !req.Model.Capabilities.Temperature {
		warm := req
		warm.Temperature = new(float64)
		if _, err := p.Complete(t.Context(), warm); !errors.Is(err, domain.ErrNoTemperature) {
			t.Errorf("temperature: %v", err)
		}
	}
	if !req.Model.Capabilities.ForcedTools {
		forced := ToolRequest(t, p, model)
		forced.ToolChoice.Mode = domain.ToolsRequired
		if _, err := p.Complete(t.Context(), forced); !errors.Is(err, domain.ErrUnsupported) {
			t.Errorf("forced tools: %v", err)
		}
	}
	if !req.Model.Capabilities.Tools {
		req.Tools = []domain.ToolDefinition{{Name: "lookup"}}
		if _, err := p.Complete(t.Context(), req); !errors.Is(err, domain.ErrUnsupported) {
			t.Errorf("tools: %v", err)
		}
	}
}

func testCancellation(t *testing.T, fixture Fixture) {
	for name, tc := range map[string]struct {
		start func(context.Context) (context.Context, context.CancelFunc)
		want  error
	}{
		"already cancelled": {func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			cancel()
			return ctx, cancel
		}, context.Canceled},
		"cancelled in flight": {func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(20*time.Millisecond, cancel)
			return ctx, cancel
		}, context.Canceled},
		"deadline": {func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, 20*time.Millisecond)
		}, context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			p, model := fixture(t, Hang)
			req := Request(t, p, model)
			ctx, cancel := tc.start(t.Context())
			defer cancel()
			checkStops(t, tc.want, func() error { _, err := p.Complete(ctx, req); return err })
		})
	}
}

func checkFailure(t *testing.T, err error, want domain.ProviderError) {
	t.Helper()
	var got *domain.ProviderError
	if !errors.As(err, &got) {
		t.Fatalf("got %v, want %+v", err, want)
	}
	if got.Kind != want.Kind || got.Retryable != want.Retryable || got.RetryAfter != want.RetryAfter {
		t.Errorf("got %+v, want %+v", *got, want)
	}
}

// checkStops runs a call whose context ends.
func checkStops(t *testing.T, want error, call func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- call() }()
	select {
	case err := <-done:
		if !errors.Is(err, want) {
			t.Errorf("got %v, want %v", err, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("provider ignored its context")
	}
}

// Request returns a minimal valid request for one of the provider's models.
func Request(t *testing.T, p providers.Provider, model string) domain.Request {
	t.Helper()
	m, err := p.Model(model)
	if err != nil {
		t.Fatal(err)
	}
	return domain.Request{
		RequestID: "request", AttemptID: "attempt", RequestedModel: m.ID, Model: m,
		Messages: []domain.Message{{Role: domain.User, Content: []domain.ContentBlock{{Type: "text", Text: "Hello"}}}},
	}
}
