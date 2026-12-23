package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bryn-rm/switchyard/internal/domain"
)

type completeFunc func(context.Context, domain.Request) (*domain.Response, error)

func (f completeFunc) Complete(ctx context.Context, req domain.Request) (*domain.Response, error) {
	return f(ctx, req)
}

const path = "/v1/chat/completions"
const valid = `{"model":"test","messages":[{"role":"user","content":"hello"}]}`

func TestChatTranslation(t *testing.T) {
	var got domain.Request
	handler := NewHandler(func() bool { return true }, completeFunc(func(ctx context.Context, r domain.Request) (*domain.Response, error) {
		got = r
		if _, ok := ctx.Deadline(); !ok {
			t.Error("missing deadline")
		}
		return &domain.Response{Model: "resolved", Choices: []domain.Choice{{Message: domain.Message{Role: domain.Assistant, Content: []domain.ContentBlock{{Type: "text", Text: "ok"}}}, FinishReason: domain.Stop}}}, nil
	}))
	body := `{"model":"test","messages":[{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}],"temperature":0,"max_completion_tokens":4}`
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader(body)))
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" || got.RequestID == "" || got.RequestID != w.Header().Get("X-Request-ID") {
		t.Fatal(w)
	}
	if got.Temperature == nil || *got.Temperature != 0 || got.MaxTokens == nil || *got.MaxTokens != 4 || got.RequestedModel != "test" || got.Messages[0].Content[1].Text != "b" {
		t.Fatalf("translation: %+v", got)
	}
	var response map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response["model"] != "resolved" || response["usage"] != nil {
		t.Fatal("incorrect model or fabricated usage")
	}
}

func TestInvalidWireInput(t *testing.T) {
	h := NewHandler(func() bool { return true }, completeFunc(func(context.Context, domain.Request) (*domain.Response, error) {
		t.Fatal("unexpected dispatch")
		return nil, nil
	}))
	for _, tc := range []struct {
		method, body, media string
		status              int
	}{
		{"GET", "", "", 405},
		{"POST", valid, "text/plain", 415},
		{"POST", strings.Repeat("x", maxBodyBytes+1), "", 413},
		{"POST", valid + valid, "", 400},
		{"POST", `{"model":"test","other":123}`, "", 400},
		{"POST", `{"messages":[{"content":12}]}`, "", 400},
		{"POST", `{"stream":true}`, "", 400},
		{"POST", `{"tools":[]}`, "", 400},
		{"POST", `{"max_tokens":1,"max_completion_tokens":2}`, "", 400},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", tc.media)
		h.ServeHTTP(w, req)
		if w.Code != tc.status || !json.Valid(w.Body.Bytes()) || w.Header().Get("X-Request-ID") == "" {
			t.Fatalf("got %d, want %d: %s", w.Code, tc.status, w.Body)
		}
	}
}

func TestFailureMapping(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{
		{errors.New("private detail"), 500},
		{&domain.ProviderError{Kind: domain.RateLimited}, 429},
		{&domain.ProviderError{Kind: domain.UpstreamFailure}, 502},
		{&domain.ProviderError{Kind: domain.Timeout}, 504},
		{context.DeadlineExceeded, 504},
		{domain.ErrModelNotFound, 404},
		{domain.ErrContextLength, 400},
	} {
		w := httptest.NewRecorder()
		writeFailure(w, tc.err)
		if w.Code != tc.status || strings.Contains(w.Body.String(), "private detail") {
			t.Errorf("%v: %d %s", tc.err, w.Code, w.Body)
		}
	}
}

func TestInvalidCompletion(t *testing.T) {
	for _, result := range []*domain.Response{
		nil,
		{Model: "test"},
		{Model: "test", Choices: []domain.Choice{{Message: domain.Message{Role: domain.User}, FinishReason: domain.Stop}}},
		{Model: "test", Choices: []domain.Choice{{Message: domain.Message{Role: domain.Assistant}, FinishReason: domain.Unknown}}},
		{Model: "test", Choices: []domain.Choice{{Message: domain.Message{Role: domain.Assistant, Content: []domain.ContentBlock{{Type: "image"}}}, FinishReason: domain.Stop}}},
	} {
		w := httptest.NewRecorder()
		writeCompletion(w, "request", result)
		if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "upstream_error") {
			t.Fatalf("invalid completion returned %d %s", w.Code, w.Body)
		}
	}
}

func TestClientCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := NewHandler(func() bool { return true }, completeFunc(func(providerCtx context.Context, r domain.Request) (*domain.Response, error) {
		cancel()
		if providerCtx.Err() != context.Canceled {
			t.Fatal("client cancellation lost")
		}
		return nil, providerCtx.Err()
	}))
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(valid))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 408 {
		t.Fatal(w.Code)
	}
}
