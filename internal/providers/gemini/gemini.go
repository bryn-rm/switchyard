// Package gemini adapts the Gemini API's generateContent method.
package gemini

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
	"github.com/bryn-rm/switchyard/internal/providers/upstream"
)

const (
	id = "gemini"
	// BaseURL is the public endpoint.
	BaseURL = "https://generativelanguage.googleapis.com"
)

// implemented lists what this adapter can translate so far.
var implemented = domain.Capabilities{Text: true}

type Provider struct {
	baseURL string
	client  *upstream.Client
}

// New sends the key in a header. The query parameter would put it in URLs.
func New(baseURL, apiKey string) *Provider {
	header := http.Header{"X-Goog-Api-Key": {apiKey}}
	return &Provider{baseURL, upstream.NewClient(header, "", classify)}
}

func (*Provider) ID() string { return id }

func (*Provider) Stream(context.Context, domain.Request) (providers.Stream, error) {
	return nil, domain.ErrUnsupported
}

type request struct {
	SystemInstruction *content         `json:"systemInstruction,omitempty"`
	Contents          []any            `json:"contents"`
	GenerationConfig  generationConfig `json:"generationConfig"`
	Store             bool             `json:"store"` // Always false, overriding the project's request logging.
}

type generationConfig struct {
	MaxOutputTokens *int `json:"maxOutputTokens,omitempty"`
}

type content struct {
	Role  string `json:"role,omitempty"`
	Parts []part `json:"parts"`
}

type part struct {
	Text string `json:"text"`
}

type responsePart struct {
	Text             *string `json:"text"`
	Thought          bool    `json:"thought"`
	ThoughtSignature string  `json:"thoughtSignature"`
}

type response struct {
	Candidates []struct {
		Content      json.RawMessage `json:"content"`
		FinishReason string          `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	Usage *struct {
		Prompt     int `json:"promptTokenCount"` // Includes the cached part.
		Candidates int `json:"candidatesTokenCount"`
		Thoughts   int `json:"thoughtsTokenCount"`
		Total      int `json:"totalTokenCount"`
		Cached     int `json:"cachedContentTokenCount"`
	} `json:"usageMetadata"`
	ResponseID string `json:"responseId"`
}

func (p *Provider) Complete(ctx context.Context, r domain.Request) (*domain.Response, error) {
	model, err := providers.Check(ctx, p, r)
	if err != nil {
		return nil, err
	}
	body, err := encode(r)
	if err != nil {
		return nil, err
	}
	var resp response
	if _, err := p.client.Post(ctx, p.baseURL+"/v1beta/models/"+model.Upstream+":generateContent", body, &resp); err != nil {
		return nil, err
	}
	return decode(r, resp)
}

func encode(r domain.Request) (request, error) {
	system, rest := upstream.SplitSystem(r.Messages)
	body := request{Contents: []any{}, GenerationConfig: generationConfig{r.MaxTokens}}
	if len(system) > 0 {
		body.SystemInstruction = &content{Parts: parts(system)}
	}
	for _, m := range rest {
		if upstream.IsSystem(m) {
			return request{}, domain.ErrSystemOrder
		}
		if m.ProviderData != nil {
			if !ownContent(m.ProviderData.Data) {
				return request{}, domain.ErrMessages
			}
			body.Contents = append(body.Contents, m.ProviderData.Data)
			continue
		}
		role := "user"
		if m.Role == domain.Assistant {
			role = "model"
		}
		if texts := upstream.Texts(m); len(texts) > 0 {
			body.Contents = append(body.Contents, content{role, parts(texts)})
		}
	}
	return body, nil
}

func parts(texts []string) []part {
	var out []part
	for _, text := range texts {
		out = append(out, part{text})
	}
	return out
}

// ownContent checks model content that a client sent back. Other part types
// could refer to files stored in the operator's account.
func ownContent(data json.RawMessage) bool {
	var c struct {
		Role  string                       `json:"role"`
		Parts []map[string]json.RawMessage `json:"parts"`
	}
	if json.Unmarshal(data, &c) != nil || c.Role != "model" || len(c.Parts) == 0 {
		return false
	}
	for _, p := range c.Parts {
		for field := range p {
			switch field {
			case "text", "thought", "thoughtSignature":
			default:
				return false
			}
		}
	}
	return true
}

func decode(r domain.Request, resp response) (*domain.Response, error) {
	invalid := upstream.Malformed(resp.ResponseID)
	var usage domain.Usage
	if u := resp.Usage; u != nil {
		usage = domain.Usage{
			Input: u.Prompt, Output: u.Candidates + u.Thoughts, Total: u.Total,
			CacheRead: u.Cached, Source: domain.Reported,
		}
	}
	if usage.Validate() != nil {
		return nil, invalid
	}
	if len(resp.Candidates) == 0 && resp.PromptFeedback.BlockReason != "" {
		return upstream.Completion(r, nil, domain.Filtered, usage, nil), nil
	}
	if len(resp.Candidates) != 1 {
		return nil, invalid
	}

	candidate := resp.Candidates[0]
	finish := domain.Unknown
	switch candidate.FinishReason {
	case "STOP":
		finish = domain.Stop
	case "MAX_TOKENS", "CONTINUATION":
		finish = domain.Length
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII":
		finish = domain.Filtered
	case "":
		return nil, invalid
	}

	var message struct {
		Parts []json.RawMessage `json:"parts"`
	}
	if len(candidate.Content) > 0 && json.Unmarshal(candidate.Content, &message) != nil {
		return nil, invalid
	}
	var texts []string
	signed := false
	for _, raw := range message.Parts {
		var p responsePart
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &p) != nil || json.Unmarshal(raw, &fields) != nil {
			return nil, invalid
		}
		if p.ThoughtSignature != "" {
			signed = true
		}
		switch {
		case p.Thought:
		case p.Text != nil:
			texts = append(texts, *p.Text)
		case p.ThoughtSignature == "" || len(fields) > 1:
			// Nothing but text was requested, so it cannot be passed on. A
			// signature can come in a part of its own.
			return nil, invalid
		}
	}
	if len(texts) == 0 && finish == domain.Stop {
		return nil, invalid
	}
	var state json.RawMessage
	if signed && ownContent(candidate.Content) {
		state = candidate.Content
	}
	return upstream.Completion(r, texts, finish, usage, state), nil
}

func classify(f upstream.Failure, pe *domain.ProviderError) error {
	var body struct {
		Error struct {
			Status  string `json:"status"`
			Details []struct {
				Type       string `json:"@type"`
				Reason     string `json:"reason"`
				RetryDelay string `json:"retryDelay"`
			} `json:"details"`
		} `json:"error"`
	}
	// The status alone decides when the body is not in the documented form.
	_ = json.Unmarshal(f.Body, &body)
	// Both are problems with the operator's project, reported as status 400.
	if body.Error.Status == "FAILED_PRECONDITION" {
		pe.Kind = domain.AuthFailed
	}
	for _, d := range body.Error.Details {
		if strings.HasPrefix(d.Reason, "API_KEY_") {
			pe.Kind = domain.AuthFailed
		}
		if delay, err := time.ParseDuration(d.RetryDelay); err == nil && delay > 0 && strings.HasSuffix(d.Type, "RetryInfo") {
			pe.RetryAfter = delay
		}
	}
	return nil
}
