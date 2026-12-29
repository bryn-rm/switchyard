package gemini

import (
	"reflect"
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

func answer(finish, parts string) string {
	return `{"candidates":[{"content":{"role":"model","parts":[` + parts + `]},"finishReason":"` + finish + `"}]}`
}

func failure(status, details string) string {
	return `{"error":{"code":400,"message":"echo of the prompt","status":"` + status + `","details":[` + details + `]}}`
}

func serve(t *testing.T, reply providertest.Reply) (*Provider, *providertest.Server) {
	s := providertest.Serve(t, func(string) providertest.Reply { return reply })
	return New(s.URL, "test-key"), s
}

func TestContract(t *testing.T) {
	replies := map[providertest.Scenario]providertest.Reply{
		providertest.Success:     {Body: success},
		providertest.Truncated:   {Body: `{"candidates":[{"finishReason":"MAX_TOKENS"}],` + usage + `}`},
		providertest.RateLimited: {Status: 429, Body: failure("RESOURCE_EXHAUSTED", `{"@type":"type.googleapis.com/google.rpc.QuotaFailure"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"2s"}`)},
		providertest.Unavailable: {Status: 503, Body: failure("UNAVAILABLE", "")},
		providertest.Timeout:     {Status: 504, Body: failure("DEADLINE_EXCEEDED", "")},
		providertest.Malformed:   {Body: `{"candidates":[]}`},
		// Captured from the live API with an invalid key, which it reports as 400.
		providertest.Unauthorized: {Status: 400, Body: failure("INVALID_ARGUMENT", `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID","domain":"googleapis.com","metadata":{"service":"generativelanguage.googleapis.com"}}`)},
		providertest.Rejected:     {Status: 400, Body: failure("INVALID_ARGUMENT", `{"@type":"type.googleapis.com/google.rpc.BadRequest","fieldViolations":[]}`)},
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
		"plain":          {answer("STOP", `{"text":"Hi"}`), "Hi", domain.Stop, false, domain.Usage{}},
		"signature last": {answer("STOP", `{"text":"Hi"},{"thoughtSignature":"s"}`), "Hi", domain.Stop, true, domain.Usage{}},
		"continuation":   {answer("CONTINUATION", `{"text":"Hi"}`), "Hi", domain.Length, false, domain.Usage{}},
		"safety":         {`{"candidates":[{"finishReason":"SAFETY"}]}`, "", domain.Filtered, false, domain.Usage{}},
		"blocked prompt": {`{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"},"usageMetadata":{"promptTokenCount":3,"totalTokenCount":3}}`, "", domain.Filtered, false, domain.Usage{Input: 3, Total: 3, Source: domain.Reported}},
		"other":          {answer("OTHER", `{"text":"Hi"}`), "Hi", domain.Unknown, false, domain.Usage{}},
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
		"no billing":     {providertest.Reply{Status: 400, Body: failure("FAILED_PRECONDITION", "")}, &domain.ProviderError{Kind: domain.AuthFailed}},
		"out of credit":  {providertest.Reply{Status: 402}, &domain.ProviderError{Kind: domain.QuotaExhausted}},
		"unasked tool":   {providertest.Reply{Body: answer("STOP", `{"functionCall":{"name":"f"}}`)}, malformed},
		"signed tool":    {providertest.Reply{Body: answer("STOP", `{"text":"Hi"},{"functionCall":{"name":"f"},"thoughtSignature":"s"}`)}, malformed},
		"only thoughts":  {providertest.Reply{Body: answer("STOP", `{"thought":true,"text":"Hmm"}`)}, malformed},
		"unfinished":     {providertest.Reply{Body: answer("", `{"text":"Hi"}`)}, malformed},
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
	providertest.Catalog(t, p, Models())
	m, err := p.Model("gemini-4-carbon")
	if err != nil || len(m.Prices) != 2 || m.Prices[1].Rates.CacheWrite != 5_000_000 || m.Prices[0].Rates.CacheWrite != 4_000_000 {
		t.Errorf("announced cache write price: %+v, %v", m.Prices, err)
	}
}
