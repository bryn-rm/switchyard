package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	if err := models.Register(p, "chat", "auto"); err != nil {
		t.Fatal(err)
	}
	return New(models, slog.New(slog.NewJSONHandler(logs, nil))), p, logs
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
		{"tools", t.Context(), func(r *domain.Request) { r.Tools = []domain.ToolDefinition{{Name: "x"}} }, domain.ErrUnsupported},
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
