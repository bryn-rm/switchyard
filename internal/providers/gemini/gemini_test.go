package gemini

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
	"github.com/bryn-rm/switchyard/internal/providers/providertest"
)

const (
	model = "gemini-helium"
	usage = `"usageMetadata":{"promptTokenCount":12,"cachedContentTokenCount":4,"candidatesTokenCount":2,"thoughtsTokenCount":7,"totalTokenCount":21}`

	signed  = `{"role":"model","parts":[{"thought":true,"text":"Hmm"},{"text":"Hello there","thoughtSignature":"Cq+/=="}]}`
	success = `{"candidates":[{"index":0,"content":` + signed + `,"finishReason":"STOP"}],` + usage + `,"modelVersion":"gemini-helium","responseId":"r-1"}`
)

func reply(finish, parts string) string {
	return `{"candidates":[{"content":{"role":"model","parts":[` + parts + `]},"finishReason":"` + finish + `"}]}`
}

func errorBody(status, details string) string {
	return `{"error":{"code":400,"message":"echo of the prompt","status":"` + status + `","details":[` + details + `]}}`
}

func serve(t *testing.T, r providertest.Reply) (*Provider, *providertest.Server) {
	s := providertest.Serve(t, func(string) providertest.Reply { return r })
	return New(s.URL, "test-key"), s
}

func TestContract(t *testing.T) {
	replies := map[providertest.Scenario]providertest.Reply{
		providertest.Success:     {Body: success},
		providertest.Truncated:   {Body: `{"candidates":[{"finishReason":"MAX_TOKENS"}],` + usage + `}`},
		providertest.RateLimited: {Status: 429, Body: errorBody("RESOURCE_EXHAUSTED", `{"@type":"type.googleapis.com/google.rpc.QuotaFailure"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"2s"}`)},
		providertest.Unavailable: {Status: 503, Body: errorBody("UNAVAILABLE", "")},
		providertest.Timeout:     {Status: 504, Body: errorBody("DEADLINE_EXCEEDED", "")},
		providertest.Malformed:   {Body: `{"candidates":[]}`},
		// Captured from the live API with an invalid key, which it reports as 400.
		providertest.Unauthorized: {Status: 400, Body: errorBody("INVALID_ARGUMENT", `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID","domain":"googleapis.com","metadata":{"service":"generativelanguage.googleapis.com"}}`)},
		providertest.Rejected:     {Status: 400, Body: errorBody("INVALID_ARGUMENT", `{"@type":"type.googleapis.com/google.rpc.BadRequest","fieldViolations":[]}`)},
		providertest.Hang:         {Hang: true},
		providertest.CallsTools:   {Body: `{"candidates":[{"content":` + calls + `,"finishReason":"STOP"}],` + usage + `}`},
	}
	fixture := func(t *testing.T, s providertest.Scenario) (providers.Provider, string) {
		p, _ := serve(t, replies[s])
		return p, model
	}
	providertest.Run(t, fixture)

	replies[providertest.Success] = providertest.Reply{Body: textStream}
	replies[providertest.Truncated] = providertest.Reply{Body: textStart + providertest.SSE(`{"candidates":[{"finishReason":"MAX_TOKENS"}],`+usage+`}`)}
	replies[providertest.Malformed] = providertest.Reply{Body: textStart + providertest.SSE(`{"candidates":`)}
	replies[providertest.CutShort] = providertest.Reply{Body: textStart}
	replies[providertest.Hang] = providertest.Reply{Body: textStart, Hang: true}
	replies[providertest.CallsTools] = providertest.Reply{Body: toolStream}
	providertest.RunStream(t, fixture)
}

const (
	parisCall = `{"functionCall":{"name":"get_weather","args":{"city":"Paris"},"id":"call_1"},"thoughtSignature":"EvYD+/=="}`
	romeCall  = `{"functionCall":{"name":"get_weather","args":{"city":"Rome"},"id":"call_2"}}`
	calls     = `{"role":"model","parts":[` + parisCall + `,` + romeCall + `]}`
)

func chunk(parts string) string {
	return `{"candidates":[{"content":{"role":"model","parts":[` + parts + `]},"index":0}],` + usage + `}`
}

// The streams are shortened from recordings of the live API, where the
// signature of a text follows in an empty part and only the first of several
// calls is signed.
var (
	textStart  = providertest.SSE(chunk(`{"thought":true,"text":"Hmm"}`), chunk(`{"text":"Hello"}`))
	textEnd    = `{"candidates":[{"content":{"role":"model","parts":[{"text":"","thoughtSignature":"Eo8G+/=="}]},"finishReason":"STOP"}],` + usage + `}`
	textStream = textStart + providertest.SSE(chunk(`{"text":" there"}`), textEnd)
	toolStream = providertest.SSE(chunk(parisCall), chunk(romeCall), reply("STOP", `{"text":""}`))
)

func collect(t *testing.T, body string) (domain.Message, *domain.Finish, error) {
	t.Helper()
	p, _ := serve(t, providertest.Reply{Body: body})
	s, err := p.Stream(t.Context(), providertest.ToolRequest(t, p, model))
	if err != nil {
		return domain.Message{}, nil, err
	}
	return providertest.Collect(t, s)
}

// Signatures keep their place. Only unsigned text fragments are joined.
func TestStreamedState(t *testing.T) {
	for body, want := range map[string]string{
		textStream: `{"role":"model","parts":[{"thought":true,"text":"Hmm"},{"text":"Hello there"},{"text":"","thoughtSignature":"Eo8G+/=="}]}`,
		toolStream: calls,
		providertest.SSE(reply("STOP", `{"text":"Hi"}`)): "",
	} {
		m, finish, err := collect(t, body)
		if err != nil {
			t.Fatal(err)
		}
		if m.ProviderData == nil {
			if want != "" {
				t.Error("no state")
			}
			continue
		}
		if got := string(m.ProviderData.Data); got != want {
			t.Errorf("got %s\nwant %s", got, want)
		}
		if u := (domain.Usage{Input: 12, Output: 9, Total: 21, CacheRead: 4, Source: domain.Reported}); finish.Usage != u {
			t.Errorf("usage %+v", finish.Usage)
		}
	}
}

// A call without an ID gets one, which the replayed message must share.
func TestCallWithoutID(t *testing.T) {
	m, _, err := collect(t, providertest.SSE(reply("STOP", `{"functionCall":{"name":"get_time"},"thoughtSignature":"s"}`)))
	if err != nil {
		t.Fatal(err)
	}
	c := m.ToolCalls[0]
	if c.ID == "" || c.Arguments != "{}" || !strings.Contains(string(m.ProviderData.Data), c.ID) {
		t.Errorf("call %+v, state %s", c, m.ProviderData.Data)
	}
}

func TestStreamFailures(t *testing.T) {
	stream := func(t *testing.T, reply providertest.Reply) error {
		_, _, err := collect(t, reply.Body)
		return err
	}
	malformed := &domain.ProviderError{Kind: domain.UpstreamFailure}
	sse := func(events ...string) providertest.Reply {
		return providertest.Reply{Body: textStart + providertest.SSE(events...)}
	}
	providertest.Failures(t, stream, map[string]struct {
		Reply providertest.Reply
		Want  error
	}{
		"overloaded":     {sse(`{"error":{"code":503,"message":"echo","status":"UNAVAILABLE"}}`), &domain.ProviderError{Kind: domain.Unavailable, Retryable: true}},
		"rate limit":     {sse(`{"error":{"code":429}}`), &domain.ProviderError{Kind: domain.RateLimited, Retryable: true}},
		"timeout":        {sse(`{"error":{"code":504}}`), &domain.ProviderError{Kind: domain.Timeout, Retryable: true}},
		"too much state": {sse(slices.Repeat([]string{chunk(`{"text":"` + strings.Repeat("a", 1<<20) + `"}`)}, 17)...), malformed},
		"other error":    {sse(`{"error":{"code":400}}`), malformed},
		"unasked part":   {sse(chunk(`{"inlineData":{}}`)), malformed},
		"unnamed call":   {sse(chunk(`{"functionCall":{}}`)), malformed},
		"negative usage": {sse(`{"usageMetadata":{"promptTokenCount":-1}}`), malformed},
	})
}

func TestToolRequest(t *testing.T) {
	p, server := serve(t, providertest.Reply{Body: toolStream})
	r := providertest.ToolRequest(t, p, model)
	content := func(text string) []domain.ContentBlock { return providertest.Message("", text).Content }
	r.Messages = []domain.Message{
		providertest.Message(domain.User, "One"),
		{Role: domain.Assistant, Content: content("Checking."), ToolCalls: []domain.ToolCall{{ID: "a", Name: "get_weather", Arguments: `{"city":"Oslo"}`}, {ID: "b", Name: "get_time"}}},
		{Role: domain.Tool, ToolCallID: "b", Content: content("noon")},
		{Role: domain.Tool, ToolCallID: "a", Content: content("")},
	}
	want := providertest.JSON(t, `{"store":false,"generationConfig":{},"contents":[
		{"role":"user","parts":[{"text":"One"}]},
		{"role":"model","parts":[{"text":"Checking."},
			{"functionCall":{"id":"a","name":"get_weather","args":{"city":"Oslo"}},"thoughtSignature":"skip_thought_signature_validator"},
			{"functionCall":{"id":"b","name":"get_time","args":{}}}]},
		{"role":"user","parts":[
			{"functionResponse":{"id":"b","name":"get_time","response":{"output":"noon"}}},
			{"functionResponse":{"id":"a","name":"get_weather","response":{"output":""}}}]}],
		"tools":[{"functionDeclarations":[
			{"name":"get_weather","description":"Current weather","parametersJsonSchema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}},
			{"name":"get_time","parametersJsonSchema":{"type":"object","properties":{}}}]}]}`)
	for i, tc := range []struct {
		choice domain.ToolChoice
		want   any
	}{
		{domain.ToolChoice{}, nil},
		{domain.ToolChoice{Mode: domain.ToolsNone}, map[string]any{"mode": "NONE"}},
		{domain.ToolChoice{Mode: domain.ToolsRequired}, map[string]any{"mode": "ANY"}},
		{domain.ToolChoice{Mode: domain.ToolNamed, Name: "get_time"}, map[string]any{"mode": "ANY", "allowedFunctionNames": []any{"get_time"}}},
	} {
		r.ToolChoice = tc.choice
		s, err := p.Stream(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
		if delete(want, "toolConfig"); tc.want != nil {
			want["toolConfig"] = map[string]any{"functionCallingConfig": tc.want}
		}
		got := server.Received()[i]
		if got.Path != "/v1beta/models/gemini-helium:streamGenerateContent?alt=sse" || !reflect.DeepEqual(got.Body, want) {
			t.Errorf("%s: got %+v\nwant %+v", got.Path, got.Body, want)
		}
	}

	r.Messages[1].ToolCalls[0].Arguments = `[]`
	if _, err := p.Stream(t.Context(), r); err != domain.ErrToolArguments {
		t.Errorf("broken arguments: %v", err)
	}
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
		providertest.Message(domain.User, "Three"),
		providertest.Own("gemini", signed),
		providertest.Message(domain.User, "Four"),
	}
	if _, err := p.Complete(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	got := server.Received()
	want := providertest.JSON(t, `{"store":false,"generationConfig":{"maxOutputTokens":50},
		"systemInstruction":{"parts":[{"text":"Be brief."}]},"contents":[
		{"role":"user","parts":[{"text":"One"}]},
		{"role":"model","parts":[{"text":"Two"}]},
		{"role":"user","parts":[{"text":"Three"}]},
		`+signed+`,
		{"role":"user","parts":[{"text":"Four"}]}]}`)
	if len(got) != 1 || got[0].Path != "/v1beta/models/gemini-helium:generateContent" || got[0].Header.Get("X-Goog-Api-Key") != "test-key" || !reflect.DeepEqual(got[0].Body, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	if strings.Contains(got[0].Path, "test-key") {
		t.Error("key in the URL")
	}

	r.Messages = append(r.Messages, providertest.Message(domain.System, "Late"))
	if _, err := p.Complete(t.Context(), r); err != domain.ErrSystemOrder {
		t.Errorf("late instructions: %v", err)
	}
}

func TestResponse(t *testing.T) {
	for name, tc := range map[string]struct {
		body, text string
		finish     domain.FinishReason
		state      bool
		usage      domain.Usage
	}{
		"signed":         {success, "Hello there", domain.Stop, true, domain.Usage{Input: 12, Output: 9, Total: 21, CacheRead: 4, Source: domain.Reported}},
		"plain":          {reply("STOP", `{"text":"Hi"}`), "Hi", domain.Stop, false, domain.Usage{}},
		"signature last": {reply("STOP", `{"text":"Hi"},{"thoughtSignature":"s"}`), "Hi", domain.Stop, true, domain.Usage{}},
		"continuation":   {reply("CONTINUATION", `{"text":"Hi"}`), "Hi", domain.Length, false, domain.Usage{}},
		"safety":         {`{"candidates":[{"finishReason":"SAFETY"}]}`, "", domain.Filtered, false, domain.Usage{}},
		"blocked prompt": {`{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"},"usageMetadata":{"promptTokenCount":3,"totalTokenCount":3}}`, "", domain.Filtered, false, domain.Usage{Input: 3, Total: 3, Source: domain.Reported}},
		"other":          {reply("OTHER", `{"text":"Hi"}`), "Hi", domain.Unknown, false, domain.Usage{}},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := serve(t, providertest.Reply{Body: tc.body})
			resp, err := p.Complete(t.Context(), providertest.Request(t, p, model))
			if err != nil {
				t.Fatal(err)
			}
			c := resp.Choices[0]
			if len(c.Message.Content) != 1 || c.Message.Content[0].Text != tc.text || c.FinishReason != tc.finish || resp.Usage != tc.usage || (c.Message.ProviderData != nil) != tc.state {
				t.Errorf("got %+v", resp)
			}
			if tc.state && !strings.Contains(tc.body, string(c.Message.ProviderData.Data)) {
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
		"no billing":     {providertest.Reply{Status: 400, Body: errorBody("FAILED_PRECONDITION", "")}, &domain.ProviderError{Kind: domain.AuthFailed}},
		"out of credit":  {providertest.Reply{Status: 402}, &domain.ProviderError{Kind: domain.QuotaExhausted}},
		"unasked part":   {providertest.Reply{Body: reply("STOP", `{"text":"Hi"},{"inlineData":{},"thoughtSignature":"s"}`)}, malformed},
		"unnamed call":   {providertest.Reply{Body: reply("STOP", `{"functionCall":{}}`)}, malformed},
		"only thoughts":  {providertest.Reply{Body: reply("STOP", `{"thought":true,"text":"Hmm"}`)}, malformed},
		"unfinished":     {providertest.Reply{Body: reply("", `{"text":"Hi"}`)}, malformed},
		"two candidates": {providertest.Reply{Body: `{"candidates":[{"finishReason":"STOP"},{"finishReason":"STOP"}]}`}, malformed},
		"negative usage": {providertest.Reply{Body: `{"usageMetadata":{"promptTokenCount":-1}}`}, malformed},
	})
}

func TestForeignStateIsRejected(t *testing.T) {
	p, server := serve(t, providertest.Reply{Body: success})
	for _, data := range []string{
		`[]`, `{}`, `{"role":"model","parts":[]}`, `{"role":"user","parts":[{"text":"a"}]}`,
		`{"role":"model","parts":[{"fileData":{"fileUri":"files/other"}}]}`,
	} {
		r := providertest.Request(t, p, model)
		r.Messages = append(r.Messages, providertest.Own("gemini", data), r.Messages[0])
		if _, err := p.Complete(t.Context(), r); err != domain.ErrMessages {
			t.Errorf("%s: %v", data, err)
		}
	}
	if len(server.Received()) != 0 {
		t.Error("sent a rejected request")
	}
}

func TestCatalog(t *testing.T) {
	p := New("", "")
	providertest.Catalog(t, p, Models(), domain.Capabilities{Text: true, Streaming: true, Tools: true, ForcedTools: true})
	m, err := p.Model("gemini-4-carbon")
	if err != nil || len(m.Prices) != 2 || m.Prices[1].Rates.CacheWrite != 5_000_000 || m.Prices[0].Rates.CacheWrite != 4_000_000 {
		t.Errorf("announced cache write price: %+v, %v", m.Prices, err)
	}
}
