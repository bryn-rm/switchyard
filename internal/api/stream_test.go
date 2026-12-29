package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
)

// streamFunc answers with the events that it returns one by one.
type streamFunc func(ctx context.Context, n int) (domain.StreamEvent, error)

func (streamFunc) Complete(context.Context, domain.Request) (*domain.Response, error) {
	return nil, errors.New("not streamed")
}

func (f streamFunc) Stream(ctx context.Context, _ domain.Request) (string, domain.Stream, error) {
	openStreams.Add(1)
	return "resolved", &testStream{ctx: ctx, next: f}, nil
}

type testStream struct {
	ctx  context.Context
	next streamFunc
	n    int
}

func (s *testStream) Next() (domain.StreamEvent, error) {
	s.n++
	return s.next(s.ctx, s.n-1)
}

func (s *testStream) Close() error { openStreams.Add(-1); return nil }

var openStreams atomic.Int64

func allClosed(t *testing.T) {
	t.Helper()
	if n := openStreams.Load(); n != 0 {
		t.Errorf("%d streams left open", n)
	}
}

func fixed(err error, events ...domain.StreamEvent) streamFunc {
	return func(_ context.Context, n int) (domain.StreamEvent, error) {
		if n < len(events) {
			return events[n], nil
		}
		return domain.StreamEvent{}, err
	}
}

func streamOptionsFor(f streamFunc) Options {
	o := options(nil)
	o.Completer = f
	return o
}

const streamed = `{"model":"test","stream":true,"messages":[{"role":"user","content":"hello"}]}`

var (
	textDelta = domain.StreamEvent{Text: "a <b>"}
	stopped   = domain.StreamEvent{Finish: &domain.Finish{Reason: domain.Stop, Usage: domain.Usage{Input: 3, Output: 2, Total: 5, CacheRead: 1, Source: domain.Reported}}}
)

// chunks checks the framing and drops the fields that every chunk repeats.
func chunks(t *testing.T, w *httptest.ResponseRecorder) []string {
	t.Helper()
	var got []string
	for event := range strings.SplitSeq(strings.TrimSuffix(w.Body.String(), "\n\n"), "\n\n") {
		data, ok := strings.CutPrefix(event, "data: ")
		if !ok || strings.Contains(data, "\n") {
			t.Fatalf("bad event %q", event)
		}
		var chunk map[string]any
		if json.Unmarshal([]byte(data), &chunk) == nil && chunk["error"] == nil {
			if chunk["id"] != "chatcmpl-"+w.Header().Get("X-Request-ID") || chunk["object"] != "chat.completion.chunk" || chunk["model"] != "resolved" || chunk["created"].(float64) < 1 {
				t.Errorf("chunk %s", data)
			}
			for _, field := range []string{"id", "object", "model", "created"} {
				delete(chunk, field)
			}
			short, _ := json.Marshal(chunk)
			data = string(short)
		}
		got = append(got, data)
	}
	return got
}

func TestStreamFormat(t *testing.T) {
	defer allClosed(t)
	call := func(d domain.ToolCallDelta) domain.StreamEvent { return domain.StreamEvent{ToolCall: &d} }
	calls := streamOptionsFor(fixed(io.EOF, textDelta,
		call(domain.ToolCallDelta{Index: 0, ID: "a", Name: "f"}), call(domain.ToolCallDelta{Index: 0, Arguments: `{"x"`}), call(domain.ToolCallDelta{Index: 1, ID: "b", Name: "g", Arguments: "{}"}), call(domain.ToolCallDelta{Index: 0, Arguments: `:1}`}),
		domain.StreamEvent{Finish: &domain.Finish{Reason: domain.ToolCalls, ProviderData: &domain.ProviderData{Provider: "p", Data: []byte(`{"s":1}`)}}}))
	w := post(NewHandler(calls), streamed)
	want := []string{
		`{"choices":[{"delta":{"content":"","role":"assistant"},"finish_reason":null,"index":0}]}`,
		`{"choices":[{"delta":{"content":"a \u003cb\u003e"},"finish_reason":null,"index":0}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"","name":"f"},"id":"a","index":0,"type":"function"}]},"finish_reason":null,"index":0}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"x\""},"index":0}]},"finish_reason":null,"index":0}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{}","name":"g"},"id":"b","index":1,"type":"function"}]},"finish_reason":null,"index":0}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":":1}"},"index":0}]},"finish_reason":null,"index":0}]}`,
		`{"choices":[{"delta":{"provider_data":{"data":{"s":1},"provider":"p"}},"finish_reason":"tool_calls","index":0}]}`,
		`[DONE]`,
	}
	if got := chunks(t, w); w.Code != 200 || !w.Flushed || w.Header().Get("Content-Type") != "text/event-stream" || !reflect.DeepEqual(got, want) {
		t.Errorf("%d %v\ngot  %s\nwant %s", w.Code, w.Header(), strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	w = post(NewHandler(streamOptionsFor(fixed(io.EOF, stopped))), strings.Replace(streamed, `"stream":true`, `"stream":true,"stream_options":{"include_usage":true}`, 1))
	want = []string{
		`{"choices":[{"delta":{"content":"","role":"assistant"},"finish_reason":null,"index":0}],"usage":null}`,
		`{"choices":[{"delta":{},"finish_reason":"stop","index":0}],"usage":null}`,
		`{"choices":[],"usage":{"completion_tokens":2,"prompt_tokens":3,"prompt_tokens_details":{"cached_tokens":1},"total_tokens":5}}`,
		`[DONE]`,
	}
	if got := chunks(t, w); !reflect.DeepEqual(got, want) {
		t.Errorf("usage: got %s", strings.Join(got, "\n"))
	}

	// An answer that opens with a call has no content, as in a unary answer.
	w = post(NewHandler(streamOptionsFor(fixed(io.EOF, call(domain.ToolCallDelta{ID: "a", Name: "f"}), domain.StreamEvent{Finish: &domain.Finish{Reason: domain.ToolCalls}}))), streamed)
	if got := chunks(t, w)[0]; got != `{"choices":[{"delta":{"role":"assistant"},"finish_reason":null,"index":0}]}` {
		t.Errorf("call first: got %s", got)
	}
}

// A model can spend its whole limit on reasoning. The message that a client
// assembles from such a stream must still be accepted as history.
func TestEmptyStreamIsValidHistory(t *testing.T) {
	defer allClosed(t)
	w := post(NewHandler(streamOptionsFor(fixed(io.EOF, domain.StreamEvent{Finish: &domain.Finish{
		Reason: domain.Length, ProviderData: &domain.ProviderData{Provider: "p", Data: []byte(`[1]`)},
	}}))), streamed)
	message := map[string]any{"content": nil}
	for _, data := range chunks(t, w) {
		var chunk struct {
			Choices []struct{ Delta map[string]any }
		}
		if data == "[DONE]" {
			continue
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatal(err)
		}
		for field, value := range chunk.Choices[0].Delta {
			message[field] = value
		}
	}
	user := map[string]any{"role": "user", "content": "hi"}
	body, _ := json.Marshal(map[string]any{"model": "test", "messages": []any{user, message, user}})
	h := NewHandler(options(func(_ context.Context, r domain.Request) (*domain.Response, error) {
		if err := r.Validate(); err != nil {
			return nil, err
		}
		return answer("ok"), nil
	}))
	if w := post(h, string(body)); w.Code != 200 {
		t.Errorf("%s: %d %s", body, w.Code, w.Body)
	}
}

// Before any output a failure has its usual status. Afterwards it can only be
// an event, and the missing [DONE] marks the answer as incomplete.
func TestStreamErrors(t *testing.T) {
	defer allClosed(t)
	limited := &domain.ProviderError{Kind: domain.RateLimited, RetryAfter: time.Second}
	for name, tc := range map[string]struct {
		next   streamFunc
		status int
		code   string
		level  string
	}{
		"at the start":            {fixed(limited), 429, "rate_limit_exceeded", "INFO"},
		"nothing at all":          {fixed(io.EOF), 502, "upstream_error", "ERROR"},
		"only an unknown outcome": {fixed(io.EOF, domain.StreamEvent{Finish: &domain.Finish{Reason: domain.Unknown}}), 502, "upstream_error", "ERROR"},
		"only bad provider data":  {fixed(io.EOF, domain.StreamEvent{Finish: &domain.Finish{Reason: domain.Stop, ProviderData: &domain.ProviderData{Provider: "p", Data: []byte("{")}}}), 502, "upstream_error", "ERROR"},
		"after some text":         {fixed(limited, textDelta), 200, "rate_limit_exceeded", "ERROR"},
		"cut short":               {fixed(io.EOF, textDelta), 200, "upstream_error", "ERROR"},
		"deadline":                {fixed(context.DeadlineExceeded, textDelta), 200, "timeout", "ERROR"},
		"cancelled":               {fixed(context.Canceled, textDelta), 200, "request_cancelled", "INFO"},
		"internal":                {fixed(errors.New("private detail"), textDelta), 200, "internal_error", "ERROR"},
		"unknown outcome":         {fixed(io.EOF, textDelta, domain.StreamEvent{Finish: &domain.Finish{Reason: domain.Unknown}}), 200, "upstream_error", "ERROR"},
		"bad provider data":       {fixed(io.EOF, textDelta, domain.StreamEvent{Finish: &domain.Finish{Reason: domain.Stop, ProviderData: &domain.ProviderData{Provider: "p", Data: []byte("{")}}}), 200, "upstream_error", "ERROR"},
	} {
		var logs bytes.Buffer
		o := streamOptionsFor(tc.next)
		o.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		w := post(NewHandler(o), streamed)
		body := w.Body.String()
		if w.Code == 200 {
			events := chunks(t, w)
			body = events[len(events)-1]
		} else if w.Header().Get("Content-Type") != "application/json" {
			t.Errorf("%s: %v", name, w.Header())
		}
		var failure struct{ Error struct{ Code string } }
		if err := json.Unmarshal([]byte(body), &failure); err != nil || w.Code != tc.status || failure.Error.Code != tc.code {
			t.Errorf("%s: %d %s", name, w.Code, body)
		}
		if s := w.Body.String(); strings.Contains(s, "[DONE]") || strings.Contains(s, "private") {
			t.Errorf("%s: body %s", name, s)
		}
		if s := logs.String(); strings.Count(s, "\n") != 1 || !strings.Contains(s, `"error_code":"`+tc.code+`"`) || !strings.Contains(s, `"level":"`+tc.level+`"`) {
			t.Errorf("%s: logs %s", name, s)
		}
	}
}

func TestStreamPanicIsLogged(t *testing.T) {
	var logs bytes.Buffer
	o := streamOptionsFor(func(_ context.Context, n int) (domain.StreamEvent, error) {
		if n > 0 {
			panic("boom")
		}
		return textDelta, nil
	})
	o.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	defer func() {
		if recover() == nil || !strings.Contains(logs.String(), `"error_code":"aborted"`) || !strings.Contains(logs.String(), `"level":"ERROR"`) {
			t.Fatalf("logs: %s", &logs)
		}
	}()
	post(NewHandler(o), streamed)
}

// dial sends a streaming request over a real connection.
func dial(t *testing.T, srv *httptest.Server) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	r, _ := http.NewRequest("POST", "http://test"+path, strings.NewReader(streamed))
	r.Header.Set("Content-Type", "application/json")
	if err := r.Write(conn); err != nil {
		t.Fatal(err)
	}
	return conn, bufio.NewReader(conn)
}

// Every event has to reach the client at once, also when the provider pauses
// for longer than the server's own write timeout.
func TestStreamIsNotBuffered(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewUnstartedServer(NewHandler(streamOptionsFor(func(ctx context.Context, n int) (domain.StreamEvent, error) {
		switch n {
		case 0:
			return textDelta, nil
		case 1:
			<-release
			return stopped, nil
		}
		return domain.StreamEvent{}, io.EOF
	})))
	srv.Config.ReadTimeout, srv.Config.WriteTimeout = 100*time.Millisecond, 100*time.Millisecond
	srv.Start()
	defer srv.Close()
	_, reader := dial(t, srv)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(resp.Body)
	for lines.Scan() && !strings.Contains(lines.Text(), "content") {
	}
	if lines.Err() != nil || !strings.Contains(lines.Text(), "content") {
		t.Fatalf("first text: %q, %v", lines.Text(), lines.Err())
	}
	time.Sleep(200 * time.Millisecond)
	close(release)
	last := ""
	for lines.Scan() {
		if lines.Text() != "" {
			last = lines.Text()
		}
	}
	if last != "data: [DONE]" || lines.Err() != nil {
		t.Errorf("ended with %q, %v", last, lines.Err())
	}
}

// A client that goes away or stops reading must end the provider's work, and
// no goroutine may stay behind.
func TestAbandonedStreams(t *testing.T) {
	for name, disconnect := range map[string]bool{"disconnected": true, "stalled": false} {
		t.Run(name, func(t *testing.T) {
			before := runtime.NumGoroutine()
			var produced atomic.Int64
			ended := make(chan error, 1)
			big := domain.StreamEvent{Text: strings.Repeat("a", 64<<10)}
			o := streamOptionsFor(func(ctx context.Context, n int) (domain.StreamEvent, error) {
				if disconnect && n > 0 {
					<-ctx.Done()
					ended <- ctx.Err()
					return domain.StreamEvent{}, ctx.Err()
				}
				if disconnect {
					return textDelta, nil
				}
				produced.Add(1)
				return big, nil
			})
			done := make(chan struct{})
			h := server{Options: o, uploadTimeout: uploadTimeout, writeTimeout: 300 * time.Millisecond}.routes()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				h.ServeHTTP(w, r)
			}))
			conn, reader := dial(t, srv)
			if _, err := http.ReadResponse(reader, nil); err != nil {
				t.Fatal(err)
			}
			if disconnect {
				for line := ""; !strings.Contains(line, "content"); {
					var err error
					if line, err = reader.ReadString('\n'); err != nil {
						t.Fatal(err)
					}
				}
				conn.Close()
				select {
				case err := <-ended:
					if err != context.Canceled {
						t.Errorf("got %v", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("provider not cancelled")
				}
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("handler still running")
			}
			if n := produced.Load(); n > 1000 {
				t.Errorf("read %d events for a client that took none", n)
			}
			conn.Close()
			srv.Close()
			allClosed(t)
			for deadline := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > before; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("%d goroutines, %d before", runtime.NumGoroutine(), before)
				}
			}
		})
	}
}

func TestToolTranslation(t *testing.T) {
	var got domain.Request
	h := NewHandler(options(func(_ context.Context, r domain.Request) (*domain.Response, error) {
		if got = r; r.Validate() != nil {
			t.Errorf("invalid: %v", r.Validate())
		}
		return &domain.Response{Model: "resolved", Choices: []domain.Choice{{FinishReason: domain.ToolCalls, Message: domain.Message{
			Role: domain.Assistant, ToolCalls: []domain.ToolCall{{ID: "a", Name: "f", Arguments: `{"x":1}`}},
		}}}}, nil
	}))
	const tools = `"tools":[{"type":"function","function":{"name":"f","description":"d","strict":true,"parameters":{"b":1,"a":2}}},{"type":"function","function":{"name":"g","parameters":null}}]`
	w := post(h, `{"model":"test","messages":[{"role":"user","content":"hi"}],`+tools+`,"tool_choice":"required","parallel_tool_calls":false}`)
	want := []domain.ToolDefinition{{Name: "f", Description: "d", Strict: true, Parameters: []byte(`{"b":1,"a":2}`)}, {Name: "g"}}
	if w.Code != 200 || !reflect.DeepEqual(got.Tools, want) || got.ToolChoice.Mode != domain.ToolsRequired || !got.SerialTools {
		t.Fatalf("%d, got %+v", w.Code, got)
	}
	var reply struct {
		Choices []struct {
			Message      json.RawMessage
			FinishReason string `json:"finish_reason"`
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	message := string(reply.Choices[0].Message)
	if reply.Choices[0].FinishReason != "tool_calls" || message != `{"content":null,"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{\"x\":1}"}}]}` {
		t.Fatalf("message %s", message)
	}

	// The reply and its result continue the conversation. An SDK can add an
	// index and the parsed arguments.
	sdk := strings.Replace(strings.Replace(message, `"id":"a"`, `"index":0,"id":"a"`, 1), `"name":"f"`, `"parsed_arguments":{"x":1},"name":"f"`, 1)
	for _, previous := range []string{message, sdk, strings.Replace(message, `"content":null,`, ``, 1)} {
		w = post(h, `{"model":"test","messages":[{"role":"user","content":"hi"},`+previous+`,{"role":"tool","name":"f","tool_call_id":"a","content":"42"}],"tools":[],"tool_choice":"none","parallel_tool_calls":false}`)
		if w.Code != 200 {
			t.Fatal(w.Body)
		}
		m := got.Messages
		if len(m[1].Content) != 0 || !reflect.DeepEqual(m[1].ToolCalls, []domain.ToolCall{{ID: "a", Name: "f", Arguments: `{"x":1}`}}) || m[2].ToolCallID != "a" || m[2].Content[0].Text != "42" || got.Tools != nil || got.SerialTools {
			t.Errorf("got %+v", got)
		}
	}

	for choice, want := range map[string]domain.ToolChoice{
		`"auto"`: {}, `null`: {}, `"none"`: {Mode: domain.ToolsNone},
		`{"type":"function","function":{"name":"g"}}`: {Mode: domain.ToolNamed, Name: "g"},
	} {
		post(h, `{"model":"test","messages":[{"role":"user","content":"hi"}],`+tools+`,"tool_choice":`+choice+`}`)
		if got.ToolChoice != want {
			t.Errorf("%s: %+v", choice, got.ToolChoice)
		}
	}
}
