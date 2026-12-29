package providers_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bryn-rm/switchyard/internal/config"
	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
	"github.com/bryn-rm/switchyard/internal/providers/anthropic"
	"github.com/bryn-rm/switchyard/internal/providers/gemini"
	"github.com/bryn-rm/switchyard/internal/providers/ollama"
	"github.com/bryn-rm/switchyard/internal/providers/openai"
	"github.com/bryn-rm/switchyard/internal/providers/providertest"
)

// TestLive calls every configured provider and can cost money, so it runs only
// on request through make test-live. It never prints prompts or answers.
func TestLive(t *testing.T) {
	if os.Getenv("SWITCHYARD_LIVE_TESTS") != "1" {
		t.Skip("set SWITCHYARD_LIVE_TESTS=1 to call real providers")
	}
	// Loading needs a gateway key beside provider keys. None is used here.
	t.Setenv("SWITCHYARD_API_KEY", strings.Repeat("k", 32))
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		provider providers.Provider
		enabled  bool
		models   []string
	}{
		{openai.New(openai.BaseURL, cfg.OpenAIKey), cfg.OpenAIKey != "", openai.Models()},
		{anthropic.New(anthropic.BaseURL, cfg.AnthropicKey), cfg.AnthropicKey != "", anthropic.Models()},
		{gemini.New(gemini.BaseURL, cfg.GeminiKey), cfg.GeminiKey != "", gemini.Models()},
		{ollama.New(cfg.Ollama.URL, cfg.Ollama.Models, cfg.Ollama.ContextWindow), len(cfg.Ollama.Models) > 0, cfg.Ollama.Models},
	} {
		t.Run(tc.provider.ID(), func(t *testing.T) {
			if !tc.enabled {
				t.Skip("not configured")
			}
			for _, model := range tc.models {
				t.Run(model, func(t *testing.T) {
					t.Parallel()
					live(t, tc.provider, model)
				})
			}
		})
	}
}

func live(t *testing.T, p providers.Provider, model string) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	limit := 2000
	r := providertest.Request(t, p, model)
	r.MaxTokens = &limit
	r.Messages = []domain.Message{
		providertest.Message(domain.System, "Answer in one short sentence."),
		providertest.Message(domain.User, "What is 17 times 23?"),
	}
	first := complete(ctx, t, p, r)

	// The second turn returns any provider data from the first. The third
	// returns what was collected from a stream.
	r.Messages = append(r.Messages, first, providertest.Message(domain.User, "Add 9 to that."))
	second := stream(ctx, t, p, r, domain.Stop)
	r.Messages = append(r.Messages, second, providertest.Message(domain.User, "Is that number prime?"))
	complete(ctx, t, p, r)

	liveTools(ctx, t, p, model)

	// 20 is above every provider's minimum and too few for a list this long.
	limit = 20
	r.Messages = []domain.Message{providertest.Message(domain.User, "Count from 1 to 500 in words.")}
	resp, err := p.Complete(ctx, r)
	if err != nil {
		t.Fatalf("truncated: %v", err)
	}
	if got := resp.Choices[0].FinishReason; got != domain.Length {
		t.Errorf("truncated: finish reason %q", got)
	}
}

// liveTools makes a streamed tool call and returns its result twice: as the
// provider sent it, and as a client that dropped the provider data would.
func liveTools(ctx context.Context, t *testing.T, p providers.Provider, model string) {
	r := providertest.ToolRequest(t, p, model)
	limit := 4000
	r.MaxTokens = &limit
	r.Messages = []domain.Message{providertest.Message(domain.User, "Use get_weather for Paris and for Rome. Then say which is warmer.")}
	caps := r.Model.Capabilities
	if caps.ForcedTools {
		r.ToolChoice = domain.ToolChoice{Mode: domain.ToolNamed, Name: providertest.Tool}
	}
	calls := stream(ctx, t, p, r, domain.ToolCalls)
	if t.Failed() {
		return
	}
	r.ToolChoice = domain.ToolChoice{}
	r.Messages = append(r.Messages, calls)
	for i, c := range calls.ToolCalls {
		result := providertest.Message(domain.Tool, []string{"12 degrees", "21 degrees"}[i%2])
		result.ToolCallID = c.ID
		r.Messages = append(r.Messages, result)
	}
	for _, data := range []*domain.ProviderData{calls.ProviderData, nil} {
		r.Messages[1].ProviderData = data
		resp, err := p.Complete(ctx, r)
		if err != nil {
			t.Errorf("results, provider data %t: %v", data != nil, err)
			continue
		}
		// A model may ask for the other city before it answers.
		if got := resp.Choices[0].FinishReason; got != domain.Stop && got != domain.ToolCalls {
			t.Errorf("results: finish reason %q", got)
		}
		if calls.ProviderData == nil {
			break
		}
	}

	if caps.StrictTools && caps.SerialTools {
		strict := providertest.ToolRequest(t, p, model)
		strict.MaxTokens, strict.SerialTools = &limit, true
		strict.Messages = r.Messages[:1]
		strict.Tools = strict.Tools[:1]
		strict.Tools[0].Strict = true
		strict.Tools[0].Parameters = []byte(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"],"additionalProperties":false}`)
		if m := stream(ctx, t, p, strict, domain.ToolCalls); len(m.ToolCalls) != 1 {
			t.Errorf("serial: %d calls", len(m.ToolCalls))
		}
	}
}

func stream(ctx context.Context, t *testing.T, p providers.Provider, r domain.Request, want domain.FinishReason) domain.Message {
	t.Helper()
	s, err := p.Stream(ctx, r)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	m, finish, err := providertest.Collect(t, s)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if finish.Reason != want || want == domain.Stop && len(m.Content) == 0 {
		t.Errorf("stream: finish reason %q, %d content blocks", finish.Reason, len(m.Content))
	}
	for _, c := range m.ToolCalls {
		if !json.Valid([]byte(c.Arguments)) {
			t.Errorf("stream: invalid arguments for %s", c.Name)
		}
	}
	if u := finish.Usage; u.Source != domain.Reported || u.Input < 1 || u.Output < 1 {
		t.Errorf("stream: usage %+v", u)
	}
	t.Logf("streamed usage %+v, %d calls, provider data %t", finish.Usage, len(m.ToolCalls), m.ProviderData != nil)
	return m
}

func complete(ctx context.Context, t *testing.T, p providers.Provider, r domain.Request) domain.Message {
	t.Helper()
	resp, err := p.Complete(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	c, u := resp.Choices[0], resp.Usage
	if c.FinishReason != domain.Stop || strings.TrimSpace(c.Message.Content[0].Text) == "" {
		t.Errorf("finish reason %q, %d content blocks", c.FinishReason, len(c.Message.Content))
	}
	if u.Source != domain.Reported || u.Input < 1 || u.Output < 1 || u.Total != u.Input+u.Output {
		t.Errorf("usage %+v", u)
	}
	t.Logf("usage %+v, provider data %t", u, c.Message.ProviderData != nil)
	return c.Message
}
