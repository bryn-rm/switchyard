package registry

import (
	"context"
	"testing"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers/mock"
)

type recordingProvider struct {
	mock.Provider
	calls []domain.Request
}

func (p *recordingProvider) Complete(ctx context.Context, r domain.Request) (*domain.Response, error) {
	p.calls = append(p.calls, r)
	return p.Provider.Complete(ctx, r)
}

func TestRegistry(t *testing.T) {
	r := New()
	p := &recordingProvider{}
	if err := r.Register(p, "chat", true, "auto"); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(p, "missing", true); err != domain.ErrModelNotFound {
		t.Fatal(err)
	}
	if err := r.Register(p, "error", true, "auto"); err == nil {
		t.Fatal("duplicate alias accepted")
	}
	if _, err := r.Resolve("mock/error"); err == nil {
		t.Fatal("failed registration was partial")
	}
	req := domain.Request{RequestID: "req", RequestedModel: "auto", Messages: []domain.Message{{Role: domain.User, Content: []domain.ContentBlock{{Type: "text", Text: "test"}}}}}
	for range 2 {
		if _, err := r.Complete(t.Context(), req); err != nil {
			t.Fatal(err)
		}
	}
	a, b := p.calls[0], p.calls[1]
	if a.Model.ID != "mock/chat" || a.RequestedModel != "auto" || a.RequestID != "req" || a.AttemptID == "" || a.AttemptID == b.AttemptID {
		t.Fatalf("bad resolution or IDs: %+v", a)
	}
	req.Tools = []domain.ToolDefinition{{Name: "x"}}
	if _, err := r.Complete(t.Context(), req); err != domain.ErrUnsupported {
		t.Fatal(err)
	}
	req.Tools = nil
	req.Stream = true
	if _, err := r.Complete(t.Context(), req); err != domain.ErrUnsupported {
		t.Fatal(err)
	}
	req.Stream = false
	req.RequestedModel = "missing"
	if _, err := r.Complete(t.Context(), req); err != domain.ErrModelNotFound {
		t.Fatal(err)
	}
	if len(p.calls) != 2 {
		t.Fatal("dispatched rejected request")
	}
}
