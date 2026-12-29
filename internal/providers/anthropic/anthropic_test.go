package anthropic

import (
	"reflect"
	"testing"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
	"github.com/bryn-rm/switchyard/internal/providers/providertest"
)

const (
	model = "claude-haiku-5-5"
	usage = `"usage":{"input_tokens":5,"cache_read_input_tokens":4,"cache_creation_input_tokens":3,"output_tokens":9}`

	thinkingBlock = `{"type":"thinking","thinking":"","signature":"EqQB+/=="}`
	textBlock     = `{"type":"text","text":"Hello there"}`
	success       = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[` + thinkingBlock + `,` + textBlock + `],"stop_reason":"end_turn","stop_sequence":null,` + usage + `}`
)

func answer(stop, content string) string {
	return `{"type":"message","role":"assistant","content":[` + content + `],"stop_reason":"` + stop + `"}`
}

func failure(kind, details string) string {
	return `{"type":"error","error":{"type":"` + kind + `","message":"echo of the prompt","details":` + details + `},"request_id":"req_1"}`
}

func serve(t *testing.T, reply providertest.Reply) (*Provider, *providertest.Server) {
	s := providertest.Serve(t, func(string) providertest.Reply { return reply })
	return New(s.URL, "test-key"), s
}

func TestContract(t *testing.T) {
	replies := map[providertest.Scenario]providertest.Reply{
		providertest.Success:      {Body: success},
		providertest.Truncated:    {Body: `{"role":"assistant","content":[` + thinkingBlock + `],"stop_reason":"max_tokens",` + usage + `}`},
		providertest.RateLimited:  {Status: 429, Header: map[string]string{"Retry-After": "2"}, Body: failure("rate_limit_error", "null")},
		providertest.Unavailable:  {Status: 529, Body: failure("overloaded_error", "null")},
		providertest.Timeout:      {Status: 504, Body: failure("timeout_error", "null")},
		providertest.Malformed:    {Body: `{"content":[]}`},
		providertest.Unauthorized: {Status: 401, Header: map[string]string{"X-Should-Retry": "false"}, Body: failure("authentication_error", "null")},
		providertest.Rejected:     {Status: 400, Body: failure("invalid_request_error", "null")},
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
		"billing":        {providertest.Reply{Status: 402, Body: failure("billing_error", "null")}, &domain.ProviderError{Kind: domain.QuotaExhausted}},
		"spend limit":    {providertest.Reply{Status: 429, Body: failure("rate_limit_error", `{"error_code":"enforced_spend_limit_reached"}`)}, &domain.ProviderError{Kind: domain.QuotaExhausted}},
		"timeout as 500": {providertest.Reply{Status: 500, Body: failure("timeout_error", "null")}, &domain.ProviderError{Kind: domain.Timeout, Retryable: true}},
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

func TestCatalog(t *testing.T) { providertest.Catalog(t, New("", ""), Models()) }
