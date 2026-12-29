package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
)

type completeFunc func(context.Context, domain.Request) (*domain.Response, error)

func (f completeFunc) Complete(ctx context.Context, req domain.Request) (*domain.Response, error) {
	return f(ctx, req)
}

func (completeFunc) Stream(context.Context, domain.Request) (string, domain.Stream, error) {
	return "", nil, domain.ErrUnsupported
}

const path = "/v1/chat/completions"
const valid = `{"model":"test","messages":[{"role":"user","content":"hello"}]}`

func options(f completeFunc) Options {
	return Options{Completer: f, Logger: slog.New(slog.DiscardHandler), RequestTimeout: 5 * time.Second}
}

func post(h http.Handler, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func answer(text string) *domain.Response {
	return &domain.Response{Model: "resolved", Choices: []domain.Choice{{Message: domain.Message{Role: domain.Assistant, Content: []domain.ContentBlock{{Type: "text", Text: text}}}, FinishReason: domain.Stop}}}
}

func errorCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct{ Error struct{ Code string } }
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
	return body.Error.Code
}

func TestChatTranslation(t *testing.T) {
	var got domain.Request
	handler := NewHandler(options(func(ctx context.Context, r domain.Request) (*domain.Response, error) {
		got = r
		if _, ok := ctx.Deadline(); !ok {
			t.Error("missing deadline")
		}
		return answer("ok"), nil
	}))
	w := post(handler, `{"model":"test","messages":[{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}],"temperature":0,"max_completion_tokens":4}`)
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
	h := NewHandler(options(func(context.Context, domain.Request) (*domain.Response, error) {
		t.Error("unexpected dispatch")
		return answer("ok"), nil
	}))
	const json = "application/json"
	user := func(content string) string {
		return `{"model":"test","messages":[{"role":"user","content":` + content + `}]}`
	}
	for _, tc := range []struct {
		method, body, media string
		status              int
		code                string
	}{
		{"GET", "", "", 405, "method_not_allowed"},
		{"POST", valid, "text/plain", 415, "unsupported_media_type"},
		{"POST", valid, "", 415, "unsupported_media_type"},
		{"POST", strings.Repeat("x", maxBodyBytes+1), json, 413, "request_too_large"},
		{"POST", valid + valid, json, 400, "invalid_request"},
		{"POST", `{"model":"test","other":123}`, json, 400, "invalid_request"},
		{"POST", `{"max_tokens":1,"max_completion_tokens":2}`, json, 400, "invalid_request"},
		{"POST", `{"stream_options":{"include_usage":true}}`, json, 400, "invalid_request"},
		{"POST", `{"stream":true,"stream_options":{"other":true}}`, json, 400, "invalid_request"},
		{"POST", `{"tools":[{"type":"custom","custom":{"name":"f"}}]}`, json, 400, "unsupported_feature"},
		{"POST", `{"tools":[{"type":"function"}]}`, json, 400, "invalid_request"},
		{"POST", `{"tools":[{"type":"function","function":{"name":"f","other":1}}]}`, json, 400, "invalid_request"},
		{"POST", `{"tool_choice":"sometimes"}`, json, 400, "invalid_request"},
		{"POST", `{"tool_choice":3}`, json, 400, "invalid_request"},
		{"POST", `{"tool_choice":{"type":"function","name":"f"}}`, json, 400, "invalid_request"},
		{"POST", `{"tool_choice":{"type":"allowed_tools","allowed_tools":{}}}`, json, 400, "unsupported_feature"},
		{"POST", `{"n":2}`, json, 400, "unsupported_feature"},
		{"POST", user(`12`), json, 400, "invalid_request"},
		{"POST", user(`["a"]`), json, 400, "invalid_request"},
		{"POST", user(`[{"text":"a"}]`), json, 400, "invalid_request"},
		{"POST", user(`[{"type":"text"}]`), json, 400, "invalid_request"},
		{"POST", user(`[{"type":"text","text":"a","other":1}]`), json, 400, "invalid_request"},
		{"POST", user(`[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]`), json, 400, "unsupported_feature"},
		{"POST", `{"messages":[{"role":"assistant","content":"a","refusal":"no"}]}`, json, 400, "unsupported_feature"},
		{"POST", `{"messages":[{"role":"assistant","content":"a","tool_calls":[{"id":"a","type":"custom"}]}]}`, json, 400, "unsupported_feature"},
		{"POST", `{"messages":[{"role":"user","content":"a","name":"n"}]}`, json, 400, "unsupported_feature"},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", tc.media)
		h.ServeHTTP(w, req)
		if code := errorCode(t, w); w.Code != tc.status || code != tc.code || w.Header().Get("X-Request-ID") == "" {
			t.Errorf("%.80s: got %d %s, want %d %s", tc.body, w.Code, code, tc.status, tc.code)
		}
	}
}

// The gateway must accept its own replies as history, including empty ones and
// the null fields an SDK adds when it dumps a message.
func TestReplayedHistory(t *testing.T) {
	var got domain.Request
	h := NewHandler(options(func(_ context.Context, r domain.Request) (*domain.Response, error) {
		got = r
		if err := r.Validate(); err != nil {
			return nil, err
		}
		resp := answer("")
		resp.Choices[0].Message.ProviderData = &domain.ProviderData{Provider: "p", Data: json.RawMessage(`[{"type":"thinking","signature":"a+/="}]`)}
		return resp, nil
	}))
	var reply struct {
		Choices []struct{ Message map[string]any }
	}
	if err := json.Unmarshal(post(h, valid).Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	message := reply.Choices[0].Message
	for _, field := range []string{"tool_calls", "tool_call_id", "refusal", "audio", "function_call", "annotations"} {
		message[field] = nil
	}
	body, _ := json.Marshal(map[string]any{
		"model": "test", "tools": nil, "stream": nil,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}, message},
	})
	if w := post(h, string(body)); w.Code != 200 {
		t.Fatal(w.Body)
	}
	d := got.Messages[1].ProviderData
	if d == nil || d.Provider != "p" || string(d.Data) != `[{"signature":"a+/=","type":"thinking"}]` {
		t.Fatalf("provider data: %+v", d)
	}
}

func TestCachedUsage(t *testing.T) {
	h := NewHandler(options(func(context.Context, domain.Request) (*domain.Response, error) {
		resp := answer("ok")
		resp.Usage = domain.Usage{Input: 10, Output: 1, Total: 11, CacheRead: 8, Source: domain.Reported}
		return resp, nil
	}))
	if w := post(h, valid); !strings.Contains(w.Body.String(), `"prompt_tokens_details":{"cached_tokens":8}`) {
		t.Fatal(w.Body)
	}
}

func TestFailureMapping(t *testing.T) {
	for _, tc := range []struct {
		err        error
		status     int
		retryAfter string
	}{
		{errors.New("private detail"), 500, ""},
		{&domain.ProviderError{Kind: domain.RateLimited, RetryAfter: 1500 * time.Millisecond}, 429, "2"},
		{&domain.ProviderError{Kind: domain.UpstreamFailure}, 502, ""},
		{&domain.ProviderError{Kind: domain.AuthFailed}, 502, ""},
		{&domain.ProviderError{Kind: domain.Rejected}, 400, ""},
		{&domain.ProviderError{Kind: domain.Unavailable}, 503, ""},
		{&domain.ProviderError{Kind: domain.Timeout}, 504, ""},
		{context.DeadlineExceeded, 504, ""},
		{domain.ErrModelNotFound, 404, ""},
		{domain.ErrContextLength, 400, ""},
		{domain.ErrTemperature, 400, ""},
	} {
		w := httptest.NewRecorder()
		(&exchange{ResponseWriter: w}).fail(tc.err)
		if w.Code != tc.status || w.Header().Get("Retry-After") != tc.retryAfter || strings.Contains(w.Body.String(), "private detail") {
			t.Errorf("%v: %d %s", tc.err, w.Code, w.Body)
		}
	}
}

func TestInvalidCompletion(t *testing.T) {
	badData := answer("ok")
	badData.Choices[0].Message.ProviderData = &domain.ProviderData{Provider: "p", Data: json.RawMessage(`{`)}
	badUsage := answer("ok")
	badUsage.Usage.Input = -1
	for _, result := range []*domain.Response{
		nil,
		badData,
		badUsage,
		{Model: "test"},
		{Model: "test", Choices: []domain.Choice{{Message: domain.Message{Role: domain.Assistant}, FinishReason: domain.ToolCalls}}},
		{Model: "test", Choices: []domain.Choice{{Message: domain.Message{Role: domain.User}, FinishReason: domain.Stop}}},
		{Model: "test", Choices: []domain.Choice{{Message: domain.Message{Role: domain.Assistant}, FinishReason: domain.Unknown}}},
		{Model: "test", Choices: []domain.Choice{{Message: domain.Message{Role: domain.Assistant, Content: []domain.ContentBlock{{Type: "image"}}}, FinishReason: domain.Stop}}},
	} {
		w := httptest.NewRecorder()
		writeCompletion(&exchange{ResponseWriter: w}, result)
		if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "upstream_error") {
			t.Fatalf("invalid completion returned %d %s", w.Code, w.Body)
		}
	}
}

func TestClientCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := NewHandler(options(func(providerCtx context.Context, r domain.Request) (*domain.Response, error) {
		cancel()
		if providerCtx.Err() != context.Canceled {
			t.Error("client cancellation lost")
		}
		return nil, providerCtx.Err()
	}))
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(valid))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 408 {
		t.Fatal(w.Code)
	}
}

// Both cases outlast the server's own write timeout, which must not cost the
// client its error response.
func TestSlowRequestsGetResponses(t *testing.T) {
	headers := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: test\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", path, len(valid))
	for _, tc := range []struct {
		name, rest string
		status     int
	}{
		{"slow upload then deadline", valid[1:], 504},
		{"stalled upload", "", 408},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := options(func(ctx context.Context, _ domain.Request) (*domain.Response, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			})
			o.RequestTimeout = 200 * time.Millisecond
			srv := httptest.NewUnstartedServer(server{Options: o, uploadTimeout: 600 * time.Millisecond, writeTimeout: writeTimeout}.routes())
			srv.Config.ReadTimeout, srv.Config.WriteTimeout = 200*time.Millisecond, 200*time.Millisecond
			srv.Start()
			defer srv.Close()

			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			io.WriteString(conn, headers+valid[:1])
			time.Sleep(300 * time.Millisecond)
			io.WriteString(conn, tc.rest)
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("got %d, want %d", resp.StatusCode, tc.status)
			}
		})
	}
}

func TestRequestLog(t *testing.T) {
	var logs bytes.Buffer
	var fail error
	o := options(func(context.Context, domain.Request) (*domain.Response, error) {
		if fail != nil {
			return nil, fail
		}
		return answer("secret completion"), nil
	})
	o.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	h := NewHandler(o)
	for _, tc := range []struct {
		name, body string
		err        error
		want       map[string]any
	}{
		{"success", valid, nil, map[string]any{"level": "INFO", "status": 200.0, "requested_model": "test", "error_code": nil}},
		{"client error", `{"model":"test","stream":true}`, nil, map[string]any{"level": "INFO", "status": 400.0, "requested_model": "test", "error_code": "unsupported_feature"}},
		{"provider error", valid, &domain.ProviderError{Kind: domain.Unavailable}, map[string]any{"level": "ERROR", "status": 503.0, "error_code": "provider_unavailable", "error": nil}},
		{"internal error", valid, errors.New("registry broke"), map[string]any{"level": "ERROR", "status": 500.0, "error_code": "internal_error", "error": "registry broke"}},
		{"long model", strings.Replace(valid, "test", strings.Repeat("m", 5000), 1), nil, map[string]any{"requested_model": strings.Repeat("m", 100)}},
	} {
		logs.Reset()
		fail = tc.err
		w := post(h, tc.body)
		var line map[string]any
		if err := json.Unmarshal(logs.Bytes(), &line); err != nil { // Also fails on a second line.
			t.Fatalf("%s: %v: %s", tc.name, err, &logs)
		}
		tc.want["request_id"], tc.want["route"] = w.Header().Get("X-Request-ID"), path
		for key, want := range tc.want {
			if line[key] != want {
				t.Errorf("%s: %s = %v, want %v", tc.name, key, line[key], want)
			}
		}
		if s := logs.String(); strings.Contains(s, "hello") || strings.Contains(s, "secret") {
			t.Errorf("%s: logged content: %s", tc.name, s)
		}
	}
}

func TestPanicIsLogged(t *testing.T) {
	var logs bytes.Buffer
	o := options(func(context.Context, domain.Request) (*domain.Response, error) { panic("boom") })
	o.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	defer func() {
		if recover() == nil || !strings.Contains(logs.String(), `"error_code":"aborted"`) {
			t.Fatalf("logs: %s", &logs)
		}
	}()
	post(NewHandler(o), valid)
}
