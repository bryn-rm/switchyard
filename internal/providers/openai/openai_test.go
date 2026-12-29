package openai

import (
	"reflect"
	"testing"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
	"github.com/bryn-rm/switchyard/internal/providers/providertest"
)

const (
	model = "gpt-6-luna"
	usage = `"usage":{"input_tokens":12,"input_tokens_details":{"cached_tokens":4,"cache_write_tokens":3},"output_tokens":9,"output_tokens_details":{"reasoning_tokens":7},"total_tokens":21}`

	reasoningItem = `{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"gAAA+/=="}`
	messageItem   = `{"type":"message","id":"msg_1","role":"assistant","status":"completed","phase":"final_answer","content":[{"type":"output_text","text":"Hello there","annotations":[]}]}`
	success       = `{"id":"resp_1","object":"response","status":"completed","error":null,"incomplete_details":null,"model":"gpt-6-luna","output":[` + reasoningItem + `,` + messageItem + `],` + usage + `}`
	truncated     = `{"id":"resp_1","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[` + reasoningItem + `],` + usage + `}`
)

func errorBody(kind, code string) string {
	return `{"error":{"type":"` + kind + `","code":"` + code + `","message":"echo of the prompt","param":null}}`
}

func serve(t *testing.T, reply providertest.Reply) (*Provider, *providertest.Server) {
	s := providertest.Serve(t, func(string) providertest.Reply { return reply })
	return New(s.URL, "test-key"), s
}

func TestContract(t *testing.T) {
	replies := map[providertest.Scenario]providertest.Reply{
		providertest.Success:      {Body: success},
		providertest.Truncated:    {Body: truncated},
		providertest.RateLimited:  {Status: 429, Header: map[string]string{"Retry-After": "2"}, Body: errorBody("rate_limit_error", "rate_limit_exceeded")},
		providertest.Unavailable:  {Status: 503, Body: errorBody("service_unavailable_error", "server_is_overloaded")},
		providertest.Timeout:      {Status: 504},
		providertest.Malformed:    {Body: `{"status":"completed"}`},
		providertest.Unauthorized: {Status: 401, Body: errorBody("invalid_request_error", "invalid_api_key")},
		providertest.Rejected:     {Status: 400, Body: errorBody("invalid_request_error", "invalid_value")},
		providertest.Hang:         {Hang: true},
		providertest.CallsTools:   {Body: completed("completed", reasoningItem+`,`+commentaryItem+`,`+callItems)},
	}
	fixture := func(t *testing.T, s providertest.Scenario) (providers.Provider, string) {
		p, _ := serve(t, replies[s])
		return p, model
	}
	providertest.Run(t, fixture)

	replies[providertest.Success] = providertest.Reply{Body: textStart + providertest.SSE(
		`{"type":"response.output_text.delta","output_index":1,"delta":" there","obfuscation":"y7l"}`,
		`{"type":"response.output_text.done","output_index":1,"text":"Hello there"}`,
		`{"type":"response.completed","response":`+success+`}`)}
	replies[providertest.Truncated] = providertest.Reply{Body: providertest.SSE(`{"type":"response.incomplete","response":` + truncated + `}`)}
	replies[providertest.Malformed] = providertest.Reply{Body: textStart + providertest.SSE(`{"type":`)}
	replies[providertest.CutShort] = providertest.Reply{Body: textStart}
	replies[providertest.Hang] = providertest.Reply{Body: textStart, Hang: true}
	replies[providertest.CallsTools] = providertest.Reply{Body: toolStream}
	providertest.RunStream(t, fixture)
}

const (
	commentaryItem = `{"type":"message","id":"msg_2","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking."}]}`
	callItems      = `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"Paris\"}"},
		{"type":"function_call","id":"fc_2","call_id":"call_2","name":"get_weather","arguments":"{\"city\":\"Rome\"}"}`
)

func completed(status, output string) string {
	return `{"status":"` + status + `","output":[` + output + `],` + usage + `}`
}

// Both streams are shortened from recordings of the live API. The fragments of
// the second call are split further, as they are for longer arguments.
var (
	textStart = providertest.SSE(
		`{"type":"response.created","response":{"status":"in_progress","output":[]}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":`+reasoningItem+`}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant","content":[]}}`,
		`{"type":"response.output_text.delta","output_index":1,"delta":"Hello"}`)
	toolStream = providertest.SSE(
		`{"type":"response.created","response":{"status":"in_progress","output":[]}}`,
		`{"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","output_index":2,"delta":"{\"city\":\"Paris\"}"}`,
		`{"type":"response.function_call_arguments.done","output_index":2,"arguments":"{\"city\":\"Paris\"}"}`,
		`{"type":"response.output_item.added","output_index":3,"item":{"type":"function_call","id":"fc_2","call_id":"call_2","name":"get_weather","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","output_index":3,"delta":"{\"ci"}`,
		`{"type":"response.function_call_arguments.delta","output_index":3,"delta":""}`,
		`{"type":"response.function_call_arguments.delta","output_index":3,"delta":"ty\":\"Rome\"}"}`,
		`{"type":"response.completed","response":`+completed("completed", callItems)+`}`)
)

func TestToolRequest(t *testing.T) {
	p, server := serve(t, providertest.Reply{Body: toolStream})
	r := providertest.ToolRequest(t, p, model)
	r.Tools[1].Strict, r.SerialTools = true, true
	r.ToolChoice = domain.ToolChoice{Mode: domain.ToolNamed, Name: "get_time"}
	r.Messages = []domain.Message{
		providertest.Message(domain.User, "One"),
		{Role: domain.Assistant, Content: providertest.Message("", "Checking.").Content, ToolCalls: []domain.ToolCall{{ID: "a", Name: "get_time", Arguments: "{}"}, {ID: "b", Name: "get_time"}}},
		{Role: domain.Tool, ToolCallID: "b", Content: providertest.Message("", "noon").Content},
		{Role: domain.Tool, ToolCallID: "a", Content: providertest.Message("", "").Content},
	}
	s, err := p.Stream(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	want := providertest.JSON(t, `{"model":"gpt-6-luna","store":false,"stream":true,"include":["reasoning.encrypted_content"],"input":[
		{"role":"user","content":[{"type":"input_text","text":"One"}]},
		{"role":"assistant","content":"Checking."},
		{"type":"function_call","call_id":"a","name":"get_time","arguments":"{}"},
		{"type":"function_call","call_id":"b","name":"get_time","arguments":""},
		{"type":"function_call_output","call_id":"b","output":"noon"},
		{"type":"function_call_output","call_id":"a","output":""}],
		"tools":[
		{"type":"function","name":"get_weather","description":"Current weather","strict":false,"parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}},
		{"type":"function","name":"get_time","strict":true,"parameters":{"type":"object","properties":{},"additionalProperties":false}}],
		"tool_choice":{"type":"function","name":"get_time"},"parallel_tool_calls":false}`)
	if got := server.Received()[0].Body; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

// Commentary before a call has to keep its label in later turns.
func TestCommentaryIsState(t *testing.T) {
	for output, want := range map[string]bool{commentaryItem + `,` + callItems: true, callItems: false, messageItem: false} {
		p, _ := serve(t, providertest.Reply{Body: completed("completed", output)})
		resp, err := p.Complete(t.Context(), providertest.ToolRequest(t, p, model))
		if err != nil {
			t.Fatal(err)
		}
		if got := resp.Choices[0].Message.ProviderData != nil; got != want {
			t.Errorf("%s: state %v", output, got)
		}
	}
}

func TestStreamFailures(t *testing.T) {
	stream := func(t *testing.T, reply providertest.Reply) error {
		p, _ := serve(t, reply)
		s, err := p.Stream(t.Context(), providertest.ToolRequest(t, p, model))
		if err == nil {
			_, _, err = providertest.Collect(t, s)
		}
		return err
	}
	malformed := &domain.ProviderError{Kind: domain.UpstreamFailure}
	sse := func(event string) providertest.Reply {
		return providertest.Reply{Body: textStart + providertest.SSE(event)}
	}
	providertest.Failures(t, stream, map[string]struct {
		Reply providertest.Reply
		Want  error
	}{
		"error event":    {sse(`{"type":"error","code":"server_is_overloaded","message":"echo"}`), &domain.ProviderError{Kind: domain.Unavailable, Retryable: true}},
		"unknown error":  {sse(`{"type":"error","code":null}`), malformed},
		"out of credit":  {sse(`{"type":"error","code":"insufficient_quota"}`), &domain.ProviderError{Kind: domain.QuotaExhausted}},
		"context length": {sse(`{"type":"error","code":"context_length_exceeded"}`), domain.ErrContextLength},
		"failed":         {sse(`{"type":"response.failed","response":{"status":"failed","error":{"code":"rate_limit_exceeded"}}}`), &domain.ProviderError{Kind: domain.RateLimited, Retryable: true}},
		"untyped":        {sse(`{}`), malformed},
		"unknown call":   {sse(`{"type":"response.function_call_arguments.delta","output_index":7,"delta":"{"}`), malformed},
	})
}

func TestRequest(t *testing.T) {
	p, server := serve(t, providertest.Reply{Body: success})
	r := providertest.Request(t, p, model)
	limit := 50
	r.MaxTokens = &limit
	r.Messages = []domain.Message{
		providertest.Message(domain.System, "Be brief."),
		providertest.Message(domain.User, "One"),
		providertest.Message(domain.Assistant, "Two"),
		providertest.Message(domain.Assistant, ""),
		providertest.Own("openai", `[`+reasoningItem+`,`+messageItem+`]`),
		providertest.Message(domain.Developer, "Be kind."),
		providertest.Message(domain.User, "Three"),
	}
	if _, err := p.Complete(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	got := server.Received()
	want := providertest.JSON(t, `{"model":"gpt-6-luna","max_output_tokens":50,"store":false,"include":["reasoning.encrypted_content"],"input":[
		{"role":"system","content":[{"type":"input_text","text":"Be brief."}]},
		{"role":"user","content":[{"type":"input_text","text":"One"}]},
		{"role":"assistant","content":"Two"},
		`+reasoningItem+`,`+messageItem+`,
		{"role":"developer","content":[{"type":"input_text","text":"Be kind."}]},
		{"role":"user","content":[{"type":"input_text","text":"Three"}]}]}`)
	if len(got) != 1 || got[0].Path != "/v1/responses" || got[0].Header.Get("Authorization") != "Bearer test-key" || !reflect.DeepEqual(got[0].Body, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func TestResponse(t *testing.T) {
	message := func(content string) string {
		return `{"status":"completed","output":[{"type":"message","role":"assistant","content":[` + content + `]}]}`
	}
	for name, tc := range map[string]struct {
		body, text string
		finish     domain.FinishReason
		state      bool
		usage      domain.Usage
	}{
		"reasoning": {success, "Hello there", domain.Stop, true, domain.Usage{Input: 12, Output: 9, Total: 21, CacheRead: 4, CacheWrite: 3, Source: domain.Reported}},
		"no usage":  {message(`{"type":"output_text","text":"Hi"}`), "Hi", domain.Stop, false, domain.Usage{}},
		"refusal":   {message(`{"type":"refusal","refusal":"No."}`), "No.", domain.Filtered, false, domain.Usage{}},
		"filtered":  {`{"status":"incomplete","incomplete_details":{"reason":"content_filter"},"output":[]}`, "", domain.Filtered, false, domain.Usage{}},
		"unknown":   {`{"status":"incomplete","incomplete_details":{"reason":"steered"},"output":[]}`, "", domain.Unknown, false, domain.Usage{}},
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
			if tc.state && string(c.Message.ProviderData.Data) != `[`+reasoningItem+`,`+messageItem+`]` {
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
		"context length":  {providertest.Reply{Status: 400, Body: errorBody("invalid_request_error", "context_length_exceeded")}, domain.ErrContextLength},
		"no such model":   {providertest.Reply{Status: 404, Body: errorBody("invalid_request_error", "model_not_found")}, domain.ErrModelNotFound},
		"out of credit":   {providertest.Reply{Status: 429, Header: map[string]string{"Retry-After": "2"}, Body: errorBody("insufficient_quota", "credit_balance_exhausted")}, &domain.ProviderError{Kind: domain.QuotaExhausted}},
		"quota type":      {providertest.Reply{Status: 429, Body: errorBody("insufficient_quota", "")}, &domain.ProviderError{Kind: domain.QuotaExhausted}},
		"failed":          {providertest.Reply{Body: `{"status":"failed","error":{"code":"server_error"}}`}, &domain.ProviderError{Kind: domain.Unavailable, Retryable: true}},
		"failed on limit": {providertest.Reply{Body: `{"status":"failed","error":{"code":"rate_limit_exceeded"}}`}, &domain.ProviderError{Kind: domain.RateLimited, Retryable: true}},
		"failed oddly":    {providertest.Reply{Body: `{"status":"failed"}`}, malformed},
		"unfinished":      {providertest.Reply{Body: `{"status":"in_progress"}`}, malformed},
		"unasked tool":    {providertest.Reply{Body: `{"status":"completed","output":[{"type":"function_call"}]}`}, malformed},
		"unasked content": {providertest.Reply{Body: `{"status":"completed","output":[{"type":"message","content":[{"type":"output_audio"}]}]}`}, malformed},
		"negative usage":  {providertest.Reply{Body: `{"status":"incomplete","output":[],"usage":{"input_tokens":-1}}`}, malformed},
	})
}

func TestForeignStateIsRejected(t *testing.T) {
	p, server := serve(t, providertest.Reply{Body: success})
	for _, data := range []string{
		`{}`, `[]`, `[1]`, `[{"type":"item_reference","id":"msg_other"}]`, `[{"id":"msg_other"}]`,
		`[{"type":"message","role":"system","content":[]}]`,
		`[{"type":"message","role":"assistant","content":[{"type":"input_file","file_id":"file_other"}]}]`,
	} {
		r := providertest.Request(t, p, model)
		r.Messages = append(r.Messages, providertest.Own("openai", data), r.Messages[0])
		if _, err := p.Complete(t.Context(), r); err != domain.ErrMessages {
			t.Errorf("%s: %v", data, err)
		}
	}
	if len(server.Received()) != 0 {
		t.Error("sent a rejected request")
	}
}

func TestCatalog(t *testing.T) {
	providertest.Catalog(t, New("", ""), Models(), domain.Capabilities{
		Text: true, Streaming: true, Tools: true, ForcedTools: true, StrictTools: true, SerialTools: true,
	})
}
