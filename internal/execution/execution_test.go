package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers/mock"
	"github.com/bryn-rm/switchyard/internal/registry"
)

// stubProvider records requests and replaces the mock's result when set.
type stubProvider struct {
	mock.Provider
	calls  []domain.Request
	result func() (*domain.Response, error)
	stream domain.Stream
}

func (p *stubProvider) Stream(ctx context.Context, r domain.Request) (domain.Stream, error) {
	p.calls = append(p.calls, r)
	if p.result != nil {
		_, err := p.result()
		return p.stream, err
	}
	return p.Provider.Stream(ctx, r)
}

func (p *stubProvider) Complete(ctx context.Context, r domain.Request) (*domain.Response, error) {
	p.calls = append(p.calls, r)
	if p.result != nil {
		return p.result()
	}
	return p.Provider.Complete(ctx, r)
}

func setup(t *testing.T) (*Executor, *stubProvider, *bytes.Buffer) {
	t.Helper()
	p, models, logs := &stubProvider{}, registry.New(), &bytes.Buffer{}
	if err := errors.Join(models.Register(p, "chat"), models.Alias("auto", "mock/chat")); err != nil {
		t.Fatal(err)
	}
	return New(models, slog.New(slog.NewJSONHandler(logs, nil)), Options{MaxAttempts: 1}), p, logs
}

func request() domain.Request {
	return domain.Request{RequestID: "req", RequestedModel: "auto", Messages: []domain.Message{{Role: domain.User, Content: []domain.ContentBlock{{Type: "text", Text: "secret prompt"}}}}}
}

func TestAttempts(t *testing.T) {
	e, p, logs := setup(t)
	for range 2 {
		if _, err := e.Complete(t.Context(), request()); err != nil {
			t.Fatal(err)
		}
	}
	a, b := p.calls[0], p.calls[1]
	if a.Model.ID != "mock/chat" || a.RequestedModel != "auto" || a.RequestID != "req" || a.AttemptID == "" || a.AttemptID == b.AttemptID {
		t.Fatalf("bad resolution or IDs: %+v", a)
	}
	for _, want := range []string{`"request_id":"req"`, `"attempt_id":"` + a.AttemptID, `"model":"mock/chat"`, `"input_tokens":2`} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs lack %s: %s", want, logs)
		}
	}
	if strings.Contains(logs.String(), "secret") {
		t.Error("prompt logged")
	}
}

func TestRejectedBeforeDispatch(t *testing.T) {
	e, p, _ := setup(t)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		change func(*domain.Request)
		want   error
	}{
		{"strict tools", t.Context(), func(r *domain.Request) { r.Tools = []domain.ToolDefinition{{Name: "x", Strict: true}} }, domain.ErrUnsupported},
		{"stream", t.Context(), func(r *domain.Request) { r.Stream = true }, domain.ErrUnsupported},
		{"model", t.Context(), func(r *domain.Request) { r.RequestedModel = "missing" }, domain.ErrModelNotFound},
		{"invalid", t.Context(), func(r *domain.Request) { r.Messages = nil }, domain.ErrMessages},
		{"cancelled", cancelled, func(*domain.Request) {}, context.Canceled},
	} {
		r := request()
		tc.change(&r)
		if _, err := e.Complete(tc.ctx, r); err != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.want)
		}
		if tc.name == "stream" {
			continue // Refused only by Complete.
		}
		if _, _, err := e.Stream(tc.ctx, r); err != tc.want {
			t.Errorf("%s: stream got %v, want %v", tc.name, err, tc.want)
		}
	}
	if len(p.calls) != 0 {
		t.Fatal("dispatched rejected request")
	}
}

func TestProviderDataStaysWithItsProvider(t *testing.T) {
	e, p, _ := setup(t)
	req := request()
	for _, provider := range []string{"mock", "other"} {
		req.Messages = append(req.Messages, domain.Message{
			Role: domain.Assistant, Content: []domain.ContentBlock{{Type: "text", Text: "a"}},
			ProviderData: &domain.ProviderData{Provider: provider, Data: []byte(`{"signature":"s"}`)},
		})
	}
	if _, err := e.Complete(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	got := p.calls[0].Messages
	if got[1].ProviderData == nil || string(got[1].ProviderData.Data) != `{"signature":"s"}` {
		t.Error("lost the provider's own data")
	}
	if got[2].ProviderData != nil {
		t.Error("sent another provider's data")
	}
	if req.Messages[2].ProviderData == nil {
		t.Error("changed the caller's request")
	}
}

func TestFailureClassification(t *testing.T) {
	e, p, logs := setup(t)
	limited := &domain.ProviderError{Kind: domain.RateLimited, UpstreamID: "up-1"}
	for _, tc := range []struct {
		name string
		resp *domain.Response
		err  error
		kind domain.ErrorKind // Empty when the original error must survive.
		log  string
	}{
		{"provider error", nil, limited, "", `"upstream_id":"up-1"`},
		{"request error", nil, domain.ErrContextLength, "", `"error_kind":"request","error":"request exceeds`},
		{"cancelled", nil, fmt.Errorf("get: %w", context.Canceled), "", `"error_kind":"cancelled"`},
		{"deadline", nil, context.DeadlineExceeded, "", `"error_kind":"deadline"`},
		{"unclassified", nil, errors.New("https://host/?key=sk-secret"), domain.UpstreamFailure, `"error_type":"*errors.errorString"`},
		{"no response", nil, nil, domain.UpstreamFailure, `"error_kind":"upstream_error"`},
	} {
		logs.Reset()
		e.health = newHealth(e.logger) // Earlier failures must not pause the model.
		p.result = func() (*domain.Response, error) { return tc.resp, tc.err }
		_, err := e.Complete(t.Context(), request())
		var pe *domain.ProviderError
		if tc.kind == "" && err != tc.err || tc.kind != "" && (!errors.As(err, &pe) || pe.Kind != tc.kind) {
			t.Errorf("%s: got %v", tc.name, err)
		}
		if !strings.Contains(logs.String(), tc.log) || strings.Contains(logs.String(), "secret") {
			t.Errorf("%s: logs %s", tc.name, logs)
		}
	}
}

// events is a stream with a fixed course. It ends with err or io.EOF.
type events struct {
	list   []domain.StreamEvent
	err    error
	closed int
}

func (s *events) Next() (domain.StreamEvent, error) {
	if len(s.list) > 0 {
		e := s.list[0]
		s.list = s.list[1:]
		return e, nil
	}
	if s.err != nil {
		return domain.StreamEvent{}, s.err
	}
	return domain.StreamEvent{}, io.EOF
}

func (s *events) Close() error { s.closed++; return nil }

func TestStream(t *testing.T) {
	text := domain.StreamEvent{Text: "secret answer"}
	finish := domain.StreamEvent{Finish: &domain.Finish{Reason: domain.Stop, Usage: domain.Usage{Input: 3, Output: 2, Total: 5, Source: domain.Reported}}}
	limited := &domain.ProviderError{Kind: domain.RateLimited}
	for name, tc := range map[string]struct {
		stream *events
		read   int // Events to read before closing. Negative reads to the end.
		kind   domain.ErrorKind
		err    error
		log    string
	}{
		"complete":        {&events{list: []domain.StreamEvent{text, finish}}, -1, "", io.EOF, `"msg":"attempt completed"`},
		"not read to end": {&events{list: []domain.StreamEvent{text, finish}}, 2, "", nil, `"output_tokens":2`},
		"failure":         {&events{list: []domain.StreamEvent{text}, err: limited}, -1, domain.RateLimited, nil, `"error_kind":"rate_limit"`},
		"cancelled":       {&events{list: []domain.StreamEvent{text}, err: context.Canceled}, -1, "", context.Canceled, `"error_kind":"cancelled"`},
		"unclassified":    {&events{err: errors.New("sk-secret")}, -1, domain.UpstreamFailure, nil, `"error_type":"*errors.errorString"`},
		"no outcome":      {&events{list: []domain.StreamEvent{text}}, -1, domain.UpstreamFailure, nil, `"msg":"attempt failed"`},
		"out of order":    {&events{list: []domain.StreamEvent{{ToolCall: &domain.ToolCallDelta{Index: 3}}}}, -1, domain.UpstreamFailure, nil, `"msg":"attempt failed"`},
		"after the end":   {&events{list: []domain.StreamEvent{text, finish, text}}, -1, domain.UpstreamFailure, nil, `"msg":"attempt completed"`},
		"abandoned":       {&events{list: []domain.StreamEvent{text, finish}}, 1, "", nil, `"error_kind":"cancelled"`},
	} {
		t.Run(name, func(t *testing.T) {
			e, p, logs := setup(t)
			p.stream, p.result = tc.stream, func() (*domain.Response, error) { return nil, nil }
			model, s, err := e.Stream(t.Context(), request())
			if !p.calls[0].Stream || p.calls[0].AttemptID == "" || err == nil && model != "mock/chat" {
				t.Fatalf("got %q, %v", model, err)
			}
			refused := err != nil // Before the first event.
			if refused != (name == "unclassified" || name == "out of order") {
				t.Fatalf("refused: %v", err)
			}
			for n := 0; err == nil && n != tc.read; n++ {
				_, err = s.Next()
			}
			var pe *domain.ProviderError
			if tc.kind == "" && err != tc.err || tc.kind != "" && (!errors.As(err, &pe) || pe.Kind != tc.kind) {
				t.Errorf("got %v", err)
			}
			if !refused {
				if err != nil {
					if _, again := s.Next(); again != err {
						t.Errorf("then %v", again)
					}
				}
				s.Close()
			}
			got := logs.String()
			if !strings.Contains(got, tc.log) || strings.Count(got, "\n") != 1 || !strings.Contains(got, `"stream":true`) || strings.Contains(got, "secret") {
				t.Errorf("logs %s", got)
			}
			if tc.stream.closed != 1 {
				t.Errorf("closed %d times", tc.stream.closed)
			}
		})
	}

	e, p, logs := setup(t)
	for _, want := range []error{limited, nil} { // Nil stands for no stream and no error.
		logs.Reset()
		p.result = func() (*domain.Response, error) { return nil, want }
		if _, s, err := e.Stream(t.Context(), request()); err == nil || s != nil || want != nil && err != want || strings.Count(logs.String(), "attempt failed") != 1 {
			t.Errorf("refused: %v, %v, logs %s", s, err, logs)
		}
	}
}
