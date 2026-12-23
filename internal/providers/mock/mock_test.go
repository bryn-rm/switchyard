package mock

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
	"github.com/bryn-rm/switchyard/internal/providers/providertest"
)

func TestContract(t *testing.T) {
	models := map[providertest.Scenario]string{
		providertest.RateLimited:  "rate-limit",
		providertest.Unavailable:  "error",
		providertest.Timeout:      "timeout",
		providertest.Malformed:    "malformed",
		providertest.Unauthorized: "unauthorized",
		providertest.Rejected:     "rejected",
	}
	providertest.Run(t, func(t *testing.T, s providertest.Scenario) (providers.Provider, string) {
		if s == providertest.Hang {
			return Provider{Latency: time.Hour}, "chat"
		}
		if model, ok := models[s]; ok {
			return Provider{}, model
		}
		return Provider{}, "chat"
	})
}

func request() domain.Request {
	return domain.Request{RequestedModel: "mock/chat", Model: domain.Model{ID: "mock/chat", Upstream: "chat"},
		Messages: []domain.Message{{Role: domain.User, Content: []domain.ContentBlock{{Type: "text", Text: "two words"}}}}}
}

func TestCompletion(t *testing.T) {
	var p providers.Provider = Provider{}
	req := request()
	for _, tc := range []struct {
		limit  int
		text   string
		finish domain.FinishReason
		count  int
	}{
		{5, "Mock response", domain.Stop, 2}, {1, "Mock", domain.Length, 1},
	} {
		req.MaxTokens = &tc.limit
		got, err := p.Complete(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		c := got.Choices[0]
		wantUsage := domain.Usage{Input: 2, Output: tc.count, Total: 2 + tc.count, Source: domain.Estimated}
		if got.Model != "mock/chat" || c.Message.Role != domain.Assistant || c.Message.Content[0].Text != tc.text || c.FinishReason != tc.finish || got.Usage != wantUsage {
			t.Fatalf("unexpected result %+v", got)
		}
	}
}

func TestContextLimit(t *testing.T) {
	p := Provider{}
	req := request()
	req.Messages[0].Content[0].Text = strings.Repeat("a ", 4096)
	if _, err := p.Complete(t.Context(), req); err != domain.ErrContextLength {
		t.Fatalf("context limit: %v", err)
	}
}

func TestLatencyAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := Provider{Latency: time.Second}
		start := time.Now()
		if _, err := p.Complete(t.Context(), request()); err != nil || time.Since(start) != p.Latency {
			t.Fatalf("latency: %v", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() { _, err := p.Complete(ctx, request()); result <- err }()
		synctest.Wait()
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation: %v", err)
		}
		ctx, stop := context.WithTimeout(t.Context(), time.Millisecond)
		defer stop()
		if _, err := p.Complete(ctx, request()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("deadline: %v", err)
		}
	})
}
