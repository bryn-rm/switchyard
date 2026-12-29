package anthropic

import (
	"reflect"
	"strings"
	"testing"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
	"github.com/bryn-rm/switchyard/internal/providers/providertest"
)

const (
	model  = "claude-haiku-5-5"
	counts = `"usage":{"input_tokens":5,"cache_read_input_tokens":4,"cache_creation_input_tokens":3,"output_tokens":9}`

	thinkingBlock = `{"type":"thinking","thinking":"","signature":"EqQB+/=="}`
	textBlock     = `{"type":"text","text":"Hello there"}`
	success       = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[` + thinkingBlock + `,` + textBlock + `],"stop_reason":"end_turn","stop_sequence":null,` + counts + `}`
)

func answer(stop, content string) string {
	return `{"type":"message","role":"assistant","content":[` + content + `],"stop_reason":"` + stop + `"}`
}

func errorBody(kind, details string) string {
	return `{"type":"error","error":{"type":"` + kind + `","message":"echo of the prompt","details":` + details + `},"request_id":"req_1"}`
}

func serve(t *testing.T, reply providertest.Reply) (*Provider, *providertest.Server) {
	s := providertest.Serve(t, func(string) providertest.Reply { return reply })
	return New(s.URL, "test-key"), s
}

func TestContract(t *testing.T) {
	replies := map[providertest.Scenario]providertest.Reply{
		providertest.Success:      {Body: success},
		providertest.Truncated:    {Body: `{"role":"assistant","content":[` + thinkingBlock + `],"stop_reason":"max_tokens",` + counts + `}`},
		providertest.RateLimited:  {Status: 429, Header: map[string]string{"Retry-After": "2"}, Body: errorBody("rate_limit_error", "null")},
		providertest.Unavailable:  {Status: 529, Body: errorBody("overloaded_error", "null")},
		providertest.Timeout:      {Status: 504, Body: errorBody("timeout_error", "null")},
		providertest.Malformed:    {Body: `{"content":[]}`},
		providertest.Unauthorized: {Status: 401, Header: map[string]string{"X-Should-Retry": "false"}, Body: errorBody("authentication_error", "null")},
		providertest.Rejected:     {Status: 400, Body: errorBody("invalid_request_error", "null")},
		providertest.Hang:         {Hang: true},
		providertest.CallsTools:   {Body: answer("tool_use", thinkingBlock+`,`+callBlocks)},
	}
	fixture := func(t *testing.T, s providertest.Scenario) (providers.Provider, string) {
		p, _ := serve(t, replies[s])
		return p, model
	}
	providertest.Run(t, fixture)

	replies[providertest.Success] = providertest.Reply{Body: textStart + providertest.SSE(
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":" there"}}`,
		`{"type":"content_block_stop","index":1}`) + end("end_turn")}
	replies[providertest.Truncated] = providertest.Reply{Body: start + end("max_tokens")}
	replies[providertest.Malformed] = providertest.Reply{Body: textStart + providertest.SSE(`{"type":`)}
	replies[providertest.CutShort] = providertest.Reply{Body: textStart}
	replies[providertest.Hang] = providertest.Reply{Body: textStart, Hang: true}
	replies[providertest.CallsTools] = providertest.Reply{Body: toolStream}
	providertest.RunStream(t, fixture)
}

const callBlocks = `{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"Paris"},"caller":{"type":"direct"}},
	{"type":"tool_use","id":"toolu_2","name":"get_weather","input":{"city":"Rome"}}`

// The streams are shortened from recordings of the live API.
var (
	start = providertest.SSE(
		`{"type":"message_start","message":{"type":"message","role":"assistant","content":[],"stop_reason":null,"usage":{"input_tokens":5,"cache_read_input_tokens":4,"cache_creation_input_tokens":3,"output_tokens":1}}}`,
		`{"type": "ping"}`)
	thinkingStream = providertest.SSE(
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}           }`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"EqQB+/=="}}`,
		`{"type":"content_block_stop","index":0}`)
	textStart = start + thinkingStream + providertest.SSE(
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hello"}}`)
	callStart = providertest.SSE(
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{},"caller":{"type":"direct"}}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"city\": \"Pari"}}`)
	toolStream = start + thinkingStream + callStart + providertest.SSE(
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"s\"}"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_2","name":"get_weather","input":{}}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"city\": \"Rome\"}"}}`,
		`{"type":"content_block_stop","index":2}`) + end("tool_use")
)

func end(reason string) string {
	return providertest.SSE(`{"type":"message_delta","delta":{"stop_reason":"`+reason+`"},"usage":{"output_tokens":9}}`, `{"type":"message_stop"}`)
}

func collect(t *testing.T, body string) (domain.Message, *domain.Finish, error) {
	t.Helper()
	p, _ := serve(t, providertest.Reply{Body: body})
	s, err := p.Stream(t.Context(), providertest.ToolRequest(t, p, model))
	if err != nil {
		return domain.Message{}, nil, err
	}
	return providertest.Collect(t, s)
}

// Signed thinking must come back exactly as a unary answer would hold it.
func TestStreamedState(t *testing.T) {
	m, finish, err := collect(t, toolStream)
	if err != nil {
		t.Fatal(err)
	}
	got := providertest.JSON(t, `{"content":`+string(m.ProviderData.Data)+`}`)
	want := providertest.JSON(t, `{"content":[`+thinkingBlock+`,`+callBlocks+`]}`)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
	if u := (domain.Usage{Input: 12, Output: 9, Total: 21, CacheRead: 4, CacheWrite: 3, Source: domain.Reported}); finish.Usage != u {
		t.Errorf("usage %+v", finish.Usage)
	}
}

func TestUnusualToolStreams(t *testing.T) {
	// Cut off inside a call, whose arguments cannot be sent back.
	m, finish, err := collect(t, start+thinkingStream+callStart+providertest.SSE(`{"type":"content_block_stop","index":1}`)+end("max_tokens"))
	if err != nil || finish.Reason != domain.Length || m.ToolCalls[0].Arguments != `{"city": "Pari` || m.ProviderData != nil {
		t.Errorf("truncated: %+v, %+v, %v", m, finish, err)
	}
	m, _, err = collect(t, start+providertest.SSE(
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_time","input":{}}}`,
		`{"type":"content_block_stop","index":0}`)+end("tool_use"))
	if err != nil || m.ToolCalls[0].Arguments != "{}" {
		t.Errorf("no arguments: %+v, %v", m, err)
	}
	// A strict call that is cut short never gets its closing event. Provider
	// data without the call would not match the results that answer it.
	m, finish, err = collect(t, start+thinkingStream+callStart+end("max_tokens"))
	if err != nil || finish.Reason != domain.Length || len(m.ToolCalls) != 1 || m.ProviderData != nil {
		t.Errorf("left open: %+v, %+v, %v", m, finish, err)
	}
	// Only the first of these gives the reason. The last has the final usage.
	m, finish, err = collect(t, textStart+providertest.SSE(
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":8}}`,
		`{"type":"message_delta","delta":{},"usage":{"output_tokens":9}}`,
		`{"type":"message_stop"}`))
	if err != nil || finish.Reason != domain.Stop || finish.Usage.Output != 9 || m.ProviderData == nil {
		t.Errorf("two deltas: %+v, %+v, %v", m, finish, err)
	}
}

func TestStreamFailures(t *testing.T) {
	stream := func(t *testing.T, reply providertest.Reply) error {
		_, _, err := collect(t, reply.Body)
		return err
	}
	malformed := &domain.ProviderError{Kind: domain.UpstreamFailure}
	event := func(kind string) providertest.Reply {
		return providertest.Reply{Body: textStart + providertest.SSE(`{"type":"error","error":{"type":"`+kind+`","message":"echo"}}`)}
	}
	sse := func(events ...string) providertest.Reply {
		return providertest.Reply{Body: providertest.SSE(events...)}
	}
	providertest.Failures(t, stream, map[string]struct {
		Reply providertest.Reply
		Want  error
	}{
		"overloaded":        {event("overloaded_error"), &domain.ProviderError{Kind: domain.Unavailable, Retryable: true}},
		"rate limit":        {event("rate_limit_error"), &domain.ProviderError{Kind: domain.RateLimited, Retryable: true}},
		"timeout":           {event("timeout_error"), &domain.ProviderError{Kind: domain.Timeout, Retryable: true}},
		"billing":           {event("billing_error"), &domain.ProviderError{Kind: domain.QuotaExhausted}},
		"new error":         {event("new_error"), malformed},
		"too much state":    {providertest.Reply{Body: textStart + strings.Repeat(providertest.SSE(`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"`+strings.Repeat("a", 1<<20)+`"}}`), 17)}, malformed},
		"untyped":           {sse(`{}`), malformed},
		"no start":          {sse(`{"type":"message_stop"}`), malformed},
		"no stop reason":    {providertest.Reply{Body: start + providertest.SSE(`{"type":"message_stop"}`)}, malformed},
		"unopened block":    {providertest.Reply{Body: start + providertest.SSE(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`)}, malformed},
		"unopened stop":     {providertest.Reply{Body: start + providertest.SSE(`{"type":"content_block_stop","index":0}`)}, malformed},
		"nested block":      {providertest.Reply{Body: textStart + thinkingStream}, malformed},
		"unasked block":     {providertest.Reply{Body: start + providertest.SSE(`{"type":"content_block_start","index":0,"content_block":{"type":"image"}}`, `{"type":"content_block_stop","index":0}`) + end("end_turn")}, malformed},
		"open call to run":  {providertest.Reply{Body: strings.TrimSuffix(toolStream, providertest.SSE(`{"type":"content_block_stop","index":2}`)+end("tool_use")) + end("tool_use")}, malformed},
		"calls without one": {providertest.Reply{Body: start + end("tool_use")}, malformed},
	})
}

func TestToolRequest(t *testing.T) {
	p, server := serve(t, providertest.Reply{Body: toolStream})
	r := providertest.ToolRequest(t, p, model)
	r.Tools[1].Strict = true
	content := func(text string) []domain.ContentBlock { return providertest.Message("", text).Content }
	r.Messages = []domain.Message{
		providertest.Message(domain.User, "One"),
		{Role: domain.Assistant, Content: content("Checking."), ToolCalls: []domain.ToolCall{{ID: "a", Name: "get_weather", Arguments: `{"city":"Oslo"}`}, {ID: "b", Name: "get_time"}}},
		{Role: domain.Tool, ToolCallID: "b", Content: content("noon")},
		{Role: domain.Tool, ToolCallID: "a", Content: content("")},
		providertest.Message(domain.System, "Be brief."),
	}
	want := providertest.JSON(t, `{"model":"claude-haiku-5-5","max_tokens":16000,"stream":true,"messages":[
		{"role":"user","content":[{"type":"text","text":"One"}]},
		{"role":"assistant","content":[{"type":"text","text":"Checking."},{"type":"tool_use","id":"a","name":"get_weather","input":{"city":"Oslo"}},{"type":"tool_use","id":"b","name":"get_time","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"b","content":[{"type":"text","text":"noon"}]},{"type":"tool_result","tool_use_id":"a"}]},
		{"role":"system","content":[{"type":"text","text":"Be brief."}]}],
		"tools":[
		{"name":"get_weather","description":"Current weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}},
		{"name":"get_time","strict":true,"input_schema":{"type":"object","properties":{},"additionalProperties":false}}]}`)
	for i, tc := range []struct {
		choice domain.ToolChoice
		serial bool
		want   any
	}{
		{domain.ToolChoice{}, false, nil},
		{domain.ToolChoice{}, true, map[string]any{"type": "auto", "disable_parallel_tool_use": true}},
		{domain.ToolChoice{Mode: domain.ToolsNone}, true, map[string]any{"type": "none"}},
		{domain.ToolChoice{Mode: domain.ToolsRequired}, false, map[string]any{"type": "any"}},
		{domain.ToolChoice{Mode: domain.ToolNamed, Name: "get_time"}, true, map[string]any{"type": "tool", "name": "get_time", "disable_parallel_tool_use": true}},
	} {
		r.ToolChoice, r.SerialTools = tc.choice, tc.serial
		s, err := p.Stream(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
		if delete(want, "tool_choice"); tc.want != nil {
			want["tool_choice"] = tc.want
		}
		if got := server.Received()[i].Body; !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v\nwant %+v", got, want)
		}
	}

	r.Messages[1].ToolCalls[0].Arguments = `{"city":"Os`
	if _, err := p.Stream(t.Context(), r); err != domain.ErrToolArguments {
		t.Errorf("broken arguments: %v", err)
	}
}

func TestRequest(t *testing.T) {
	p, server := serve(t, providertest.Reply{Body: success})
	r := providertest.Request(t, p, model)
	r.Messages = []domain.Message{
		providertest.Message(domain.System, "Be brief."),
		providertest.Message(domain.Developer, "Be kind."),
		providertest.Message(domain.User, "One"),
		providertest.Message(domain.Assistant, ""),
		providertest.Own("anthropic", `[`+thinkingBlock+`,`+textBlock+`]`),
		providertest.Message(domain.User, "Two"),
		providertest.Message(domain.Developer, "Answer in French."),
	}
	if _, err := p.Complete(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	limit := 50
	r.MaxTokens = &limit
	r.Messages = r.Messages[2:3]
	if _, err := p.Complete(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	got := server.Received()
	want := []map[string]any{
		providertest.JSON(t, `{"model":"claude-haiku-5-5","max_tokens":16000,
			"system":[{"type":"text","text":"Be brief."},{"type":"text","text":"Be kind."}],"messages":[
			{"role":"user","content":[{"type":"text","text":"One"}]},
			{"role":"assistant","content":[`+thinkingBlock+`,`+textBlock+`]},
			{"role":"user","content":[{"type":"text","text":"Two"}]},
			{"role":"system","content":[{"type":"text","text":"Answer in French."}]}]}`),
		providertest.JSON(t, `{"model":"claude-haiku-5-5","max_tokens":50,"messages":[{"role":"user","content":[{"type":"text","text":"One"}]}]}`),
	}
	for i := range want {
		if !reflect.DeepEqual(got[i].Body, want[i]) {
			t.Errorf("got %+v\nwant %+v", got[i].Body, want[i])
		}
	}
	h := got[0].Header
	if got[0].Path != "/v1/messages" || h.Get("X-Api-Key") != "test-key" || h.Get("Anthropic-Version") != "2026-10-21" {
		t.Errorf("path %s, headers %v", got[0].Path, h)
	}
}

func TestSystemPlacement(t *testing.T) {
	p, server := serve(t, providertest.Reply{Body: success})
	s, u, a := providertest.Message(domain.System, "s"), providertest.Message(domain.User, "u"), providertest.Message(domain.Assistant, "a")
	for name, tc := range map[string]struct {
		messages []domain.Message
		want     error
	}{
		"before the answer":    {[]domain.Message{u, s, a, u}, nil},
		"two at the end":       {[]domain.Message{s, u, s, s}, nil},
		"after the answer":     {[]domain.Message{u, a, s, u}, domain.ErrSystemOrder},
		"before the user":      {[]domain.Message{u, s, u}, domain.ErrSystemOrder},
		"two before the user":  {[]domain.Message{u, s, s, u}, domain.ErrSystemOrder},
		"two after the answer": {[]domain.Message{u, a, s, s}, domain.ErrSystemOrder},
	} {
		before := len(server.Received())
		r := providertest.Request(t, p, model)
		r.Messages = tc.messages
		if _, err := p.Complete(t.Context(), r); err != tc.want {
			t.Errorf("%s: %v", name, err)
		}
		if sent := len(server.Received()) > before; sent != (tc.want == nil) {
			t.Errorf("%s: sent %v", name, sent)
		}
	}
}

func TestResponse(t *testing.T) {
	for name, tc := range map[string]struct {
		body, text string
		finish     domain.FinishReason
		state      bool
		usage      domain.Usage
	}{
		"thinking":       {success, "Hello there", domain.Stop, true, domain.Usage{Input: 12, Output: 9, Total: 21, CacheRead: 4, CacheWrite: 3, Source: domain.Reported}},
		"plain":          {answer("stop_sequence", textBlock), "Hello there", domain.Stop, false, domain.Usage{}},
		"empty answer":   {answer("end_turn", ""), "", domain.Stop, false, domain.Usage{}},
		"context window": {answer("model_context_window_exceeded", textBlock), "Hello there", domain.Length, false, domain.Usage{}},
		"refusal":        {answer("refusal", ""), "", domain.Filtered, false, domain.Usage{}},
		"pause":          {answer("pause_turn", textBlock), "Hello there", domain.Unknown, false, domain.Usage{}},
		"new reason":     {answer("something_new", textBlock), "Hello there", domain.Unknown, false, domain.Usage{}},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := serve(t, providertest.Reply{Body: tc.body})
			resp, err := p.Complete(t.Context(), providertest.Request(t, p, model))
			if err != nil {
				t.Fatal(err)
			}
			c := resp.Choices[0]
			if c.Message.Content[0].Text != tc.text || c.FinishReason != tc.finish || resp.Usage != tc.usage || (c.Message.ProviderData != nil) != tc.state {
				t.Errorf("got %+v", resp)
			}
			if tc.state && string(c.Message.ProviderData.Data) != `[`+thinkingBlock+`,`+textBlock+`]` {
				t.Errorf("state changed: %s", c.Message.ProviderData.Data)
			}
		})
	}
}

func TestFailures(t *testing.T) {
	complete := func(t *testing.T, reply providertest.Reply) error {
		p, _ := serve(t, reply)
		_, err := p.Complete(t.Context(), providertest.Request(t, p, model))
		return err
	}
	malformed := &domain.ProviderError{Kind: domain.UpstreamFailure}
	providertest.Failures(t, complete, map[string]struct {
		Reply providertest.Reply
		Want  error
	}{
		"billing":        {providertest.Reply{Status: 402, Body: errorBody("billing_error", "null")}, &domain.ProviderError{Kind: domain.QuotaExhausted}},
		"spend limit":    {providertest.Reply{Status: 429, Body: errorBody("rate_limit_error", `{"error_code":"enforced_spend_limit_reached"}`)}, &domain.ProviderError{Kind: domain.QuotaExhausted}},
		"timeout as 500": {providertest.Reply{Status: 500, Body: errorBody("timeout_error", "null")}, &domain.ProviderError{Kind: domain.Timeout, Retryable: true}},
		"do not retry":   {providertest.Reply{Status: 500, Header: map[string]string{"X-Should-Retry": "false"}}, &domain.ProviderError{Kind: domain.Unavailable}},
		"unasked tool":   {providertest.Reply{Body: answer("tool_use", `{"type":"tool_use"}`)}, malformed},
		"no stop reason": {providertest.Reply{Body: `{"role":"assistant","content":[` + textBlock + `]}`}, malformed},
		"negative usage": {providertest.Reply{Body: `{"role":"assistant","content":[],"stop_reason":"end_turn","usage":{"output_tokens":-1}}`}, malformed},
	})
}

func TestForeignStateIsRejected(t *testing.T) {
	p, server := serve(t, providertest.Reply{Body: success})
	for _, data := range []string{`{}`, `[]`, `["text"]`, `[{"text":"no type"}]`, `[{"type":"image","source":{"type":"file","file_id":"file_other"}}]`} {
		r := providertest.Request(t, p, model)
		r.Messages = append(r.Messages, providertest.Own("anthropic", data), r.Messages[0])
		if _, err := p.Complete(t.Context(), r); err != domain.ErrMessages {
			t.Errorf("%s: %v", data, err)
		}
	}
	if len(server.Received()) != 0 {
		t.Error("sent a rejected request")
	}
}

func TestCatalog(t *testing.T) {
	want := domain.Capabilities{Text: true, Streaming: true, Tools: true, StrictTools: true, SerialTools: true}
	forced := want
	forced.ForcedTools = true
	for _, name := range Models() {
		if name == model {
			providertest.Catalog(t, New("", ""), []string{name}, forced)
		} else {
			providertest.Catalog(t, New("", ""), []string{name}, want)
		}
	}
}
