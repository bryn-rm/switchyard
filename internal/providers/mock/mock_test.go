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
)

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

func TestFailures(t *testing.T) {
	p := Provider{}
	req := request()
	if s, err := p.Stream(t.Context(), req); s != nil || !errors.Is(err, domain.ErrUnsupported) {
		t.Fatal("expected unsupported stream")
	}
	req.Messages[0].Content[0].Text = strings.Repeat("a ", 4096)
	if _, err := p.Complete(t.Context(), req); err != domain.ErrContextLength {
		t.Fatalf("context limit: %v", err)
	}
	req = request()
	req.Model.Upstream = "error"
	_, err := p.Complete(t.Context(), req)
	var pe *domain.ProviderError
	if !errors.As(err, &pe) || pe.Kind != domain.Unavailable || !pe.Retryable {
		t.Fatalf("failure: %v", err)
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
