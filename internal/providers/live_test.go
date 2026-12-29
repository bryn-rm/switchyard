package providers_test

import (
	"context"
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

	// The second turn returns any provider data from the first.
	r.Messages = append(r.Messages, first, providertest.Message(domain.User, "Add 9 to that."))
	complete(ctx, t, p, r)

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
