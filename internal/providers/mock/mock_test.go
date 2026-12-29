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
	streaming := false
	fixture := func(t *testing.T, s providertest.Scenario) (providers.Provider, string) {
		if s == providertest.Hang && streaming {
			return slowStart{}, "chat"
		}
		if s == providertest.Hang {
			return Provider{Latency: time.Hour}, "chat"
		}
		if model, ok := models[s]; ok {
			return Provider{}, model
		}
		return Provider{}, "chat"
	}
	providertest.Run(t, fixture)
	streaming, models[providertest.CutShort] = true, "interrupted"
	providertest.RunStream(t, fixture)
}

// slowStart sends the first event at once and the others after an hour.
type slowStart struct{ Provider }

func (p slowStart) Stream(ctx context.Context, r domain.Request) (domain.Stream, error) {
	s, err := p.Provider.Stream(ctx, r)
	if err != nil {
		return nil, err
	}
	return &slowStream{Stream: s}, nil
}

type slowStream struct {
	domain.Stream
	begun bool
}

func (s *slowStream) Next() (domain.StreamEvent, error) {
	if s.begun {
		s.Stream.(*stream).latency = time.Hour
	}
	s.begun = true
	return s.Stream.Next()
}

func TestToolChoice(t *testing.T) {
	p := Provider{}
	for name, tc := range map[string]struct {
		change func(*domain.Request)
		want   int
	}{
		"auto":     {func(*domain.Request) {}, 2},
		"none":     {func(r *domain.Request) { r.ToolChoice.Mode = domain.ToolsNone }, 0},
		"named":    {func(r *domain.Request) { r.ToolChoice = domain.ToolChoice{Mode: domain.ToolNamed, Name: "get_time"} }, 1},
		"serial":   {func(r *domain.Request) { r.SerialTools = true }, 1},
		"answered": {func(r *domain.Request) { r.Messages = append(r.Messages, providertest.Message(domain.Assistant, "a")) }, 0},
	} {
		r := providertest.ToolRequest(t, p, "chat")
		tc.change(&r)
		resp, err := p.Complete(t.Context(), r)
		if err != nil || len(resp.Choices[0].Message.ToolCalls) != tc.want {
			t.Errorf("%s: %+v, %v", name, resp, err)
		}
	}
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
