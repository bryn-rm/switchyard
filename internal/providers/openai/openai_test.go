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

func failure(kind, code string) string {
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
		providertest.RateLimited:  {Status: 429, Header: map[string]string{"Retry-After": "2"}, Body: failure("rate_limit_error", "rate_limit_exceeded")},
		providertest.Unavailable:  {Status: 503, Body: failure("service_unavailable_error", "server_is_overloaded")},
		providertest.Timeout:      {Status: 504},
		providertest.Malformed:    {Body: `{"status":"completed"}`},
		providertest.Unauthorized: {Status: 401, Body: failure("invalid_request_error", "invalid_api_key")},
		providertest.Rejected:     {Status: 400, Body: failure("invalid_request_error", "invalid_value")},
		providertest.Hang:         {Hang: true},
	}
	providertest.Run(t, func(t *testing.T, s providertest.Scenario) (providers.Provider, string) {
		p, _ := serve(t, replies[s])
		return p, model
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
		"context length":  {providertest.Reply{Status: 400, Body: failure("invalid_request_error", "context_length_exceeded")}, domain.ErrContextLength},
		"no such model":   {providertest.Reply{Status: 404, Body: failure("invalid_request_error", "model_not_found")}, domain.ErrModelNotFound},
		"out of credit":   {providertest.Reply{Status: 429, Header: map[string]string{"Retry-After": "2"}, Body: failure("insufficient_quota", "credit_balance_exhausted")}, &domain.ProviderError{Kind: domain.QuotaExhausted}},
		"quota type":      {providertest.Reply{Status: 429, Body: failure("insufficient_quota", "")}, &domain.ProviderError{Kind: domain.QuotaExhausted}},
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

func TestCatalog(t *testing.T) { providertest.Catalog(t, New("", ""), Models()) }
