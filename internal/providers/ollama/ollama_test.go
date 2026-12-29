package ollama

import (
	"reflect"
	"testing"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
	"github.com/bryn-rm/switchyard/internal/providers/providertest"
)

const (
	model = "qwen3:0.6b"
	// The next three were captured from Ollama 0.40.25, with durations removed.
	show      = `{"capabilities":["completion","tools","thinking"],"model_info":{"qwen3.context_length":40960}}`
	truncated = `{"model":"qwen3:0.6b","created_at":"2026-12-23T17:18:24.048291467Z","message":{"role":"assistant","content":""},"done":true,"done_reason":"length","prompt_eval_count":13,"prompt_eval_cached_count":1,"eval_count":1}`
	tooLong   = `{"error":"the prompt is longer than the context length currently available to the model; shorten the prompt, adjust the context length in settings, or use a model with a longer context length"}`

	success = `{"model":"qwen3:0.6b","message":{"role":"assistant","content":"Hello there","thinking":"Hmm"},"done":true,"done_reason":"stop","prompt_eval_count":12,"prompt_eval_cached_count":4,"eval_count":9}`
)

func serve(t *testing.T, show, chat providertest.Reply) (*Provider, *providertest.Server) {
	s := providertest.Serve(t, func(path string) providertest.Reply {
		if path == "/api/show" {
			return show
		}
		return chat
	})
	return New(s.URL+"/", []string{model}, 4096), s
}

func TestContract(t *testing.T) {
	replies := map[providertest.Scenario]providertest.Reply{
		providertest.Success:      {Body: success},
		providertest.Truncated:    {Body: truncated},
		providertest.RateLimited:  {Status: 429, Header: map[string]string{"Retry-After": "2"}, Body: `{"error":"slow down"}`},
		providertest.Unavailable:  {Status: 503, Body: `{"error":"server busy"}`},
		providertest.Timeout:      {Status: 504},
		providertest.Malformed:    {Body: `{"done":true}`},
		providertest.Unauthorized: {Status: 401},
		providertest.Rejected:     {Status: 400, Body: tooLong},
		providertest.Hang:         {Hang: true},
	}
	providertest.Run(t, func(t *testing.T, s providertest.Scenario) (providers.Provider, string) {
		p, _ := serve(t, providertest.Reply{Body: show}, replies[s])
		return p, model
	})
}

func TestRequest(t *testing.T) {
	p, server := serve(t, providertest.Reply{Body: show}, providertest.Reply{Body: success})
	r := providertest.Request(t, p, model)
	limit, temperature := 50, 0.0
	r.MaxTokens, r.Temperature = &limit, &temperature
	r.Messages = []domain.Message{
		providertest.Message(domain.Developer, "Be brief."),
		{Role: domain.User, Content: []domain.ContentBlock{{Type: "text", Text: "One"}, {Type: "text", Text: "Two"}}},
	}
	if _, err := p.Complete(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	r.MaxTokens, r.Temperature = nil, nil
	r.Messages = r.Messages[1:]
	if _, err := p.Complete(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	got := server.Received()
	if len(got) != 4 || got[0].Path != "/api/show" || !reflect.DeepEqual(got[0].Body, providertest.JSON(t, `{"model":"qwen3:0.6b"}`)) {
		t.Fatalf("got %+v", got)
	}
	for i, want := range map[int]string{
		1: `{"model":"qwen3:0.6b","stream":false,"truncate":false,"shift":false,"options":{"num_ctx":4096,"num_predict":50,"temperature":0},
			"messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"One\nTwo"}]}`,
		3: `{"model":"qwen3:0.6b","stream":false,"truncate":false,"shift":false,"options":{"num_ctx":4096},"messages":[{"role":"user","content":"One\nTwo"}]}`,
	} {
		if got[i].Path != "/api/chat" || !reflect.DeepEqual(got[i].Body, providertest.JSON(t, want)) {
			t.Errorf("got %+v\nwant %s", got[i], want)
		}
	}
}

// The prompt must not reach a server that would forward it or cannot chat.
func TestUnsuitableModelGetsNoPrompt(t *testing.T) {
	for name, tc := range map[string]struct {
		show providertest.Reply
		want error
	}{
		"hosted elsewhere": {providertest.Reply{Body: `{"remote_host":"https://ollama.com:443","remote_model":"big","capabilities":["completion"]}`}, domain.ErrModelNotFound},
		"not pulled":       {providertest.Reply{Status: 404, Body: `{"error":"model 'qwen3:0.6b' not found"}`}, domain.ErrModelNotFound},
		"embedding model":  {providertest.Reply{Body: `{"capabilities":["embedding"]}`}, domain.ErrUnsupported},
	} {
		p, server := serve(t, tc.show, providertest.Reply{Body: success})
		if _, err := p.Complete(t.Context(), providertest.Request(t, p, model)); err != tc.want {
			t.Errorf("%s: %v", name, err)
		}
		if len(server.Received()) != 1 {
			t.Errorf("%s: sent the prompt", name)
		}
	}
}

func TestResponse(t *testing.T) {
	for name, tc := range map[string]struct {
		body, text string
		finish     domain.FinishReason
		usage      domain.Usage
	}{
		"thinking is dropped": {success, "Hello there", domain.Stop, domain.Usage{Input: 12, Output: 9, Total: 21, CacheRead: 4, Source: domain.Reported}},
		"truncated":           {truncated, "", domain.Length, domain.Usage{Input: 13, Output: 1, Total: 14, CacheRead: 1, Source: domain.Reported}},
		"no usage":            {`{"message":{"role":"assistant","content":"Hi"},"done":true,"done_reason":"stop"}`, "Hi", domain.Stop, domain.Usage{}},
		"unloaded":            {`{"message":{"role":"assistant","content":""},"done":true,"done_reason":"unload"}`, "", domain.Unknown, domain.Usage{}},
	} {
		p, _ := serve(t, providertest.Reply{Body: show}, providertest.Reply{Body: tc.body})
		resp, err := p.Complete(t.Context(), providertest.Request(t, p, model))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		c := resp.Choices[0]
		if c.Message.Content[0].Text != tc.text || c.FinishReason != tc.finish || resp.Usage != tc.usage || c.Message.ProviderData != nil {
			t.Errorf("%s: got %+v", name, resp)
		}
	}
}

func TestFailures(t *testing.T) {
	complete := func(t *testing.T, reply providertest.Reply) error {
		p, _ := serve(t, providertest.Reply{Body: show}, reply)
		_, err := p.Complete(t.Context(), providertest.Request(t, p, model))
		return err
	}
	malformed := &domain.ProviderError{Kind: domain.UpstreamFailure}
	providertest.Failures(t, complete, map[string]struct {
		Reply providertest.Reply
		Want  error
	}{
		"unfinished":        {providertest.Reply{Body: `{"message":{"role":"assistant","content":"Hi"},"done":false}`}, malformed},
		"answered remotely": {providertest.Reply{Body: `{"remote_host":"https://ollama.com:443","message":{"role":"assistant","content":"Hi"},"done":true}`}, malformed},
		"unasked tool":      {providertest.Reply{Body: `{"message":{"role":"assistant","tool_calls":[{}]},"done":true}`}, malformed},
		"negative usage":    {providertest.Reply{Body: `{"message":{"role":"assistant"},"done":true,"prompt_eval_count":-1}`}, malformed},
	})
}

func TestDeployment(t *testing.T) {
	for url, want := range map[string]domain.DataPolicy{
		"http://127.0.0.1:11434": domain.LocalOnly, "http://localhost:11434": domain.LocalOnly, "http://[::1]:11434": domain.LocalOnly,
		"http://ollama:11434": domain.OperatorHosted, "https://192.168.1.5": domain.OperatorHosted, "http://localhost.example.com": domain.OperatorHosted,
	} {
		m, err := New(url, []string{model}, 4096).Model(model)
		if err != nil || m.Validate() != nil || m.DataPolicy != want || (m.Deployment == domain.Local) != (want == domain.LocalOnly) {
			t.Errorf("%s: %+v, %v", url, m, err)
		}
	}
}
