// Package openai adapts the OpenAI Responses API. It is used in place of chat
// completions because newer models only support tool calling there, and because
// it returns the reasoning state that later turns need.
package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
	"github.com/bryn-rm/switchyard/internal/providers/upstream"
)

const (
	id = "openai"
	// BaseURL is the public endpoint.
	BaseURL = "https://api.openai.com"
)

// implemented lists what this adapter can translate so far.
var implemented = domain.Capabilities{Text: true}

type Provider struct {
	url    string
	client *upstream.Client
}

func New(baseURL, apiKey string) *Provider {
	header := http.Header{"Authorization": {"Bearer " + apiKey}}
	return &Provider{baseURL + "/v1/responses", upstream.NewClient(header, "X-Request-Id", classify)}
}

func (*Provider) ID() string { return id }

func (*Provider) Stream(context.Context, domain.Request) (providers.Stream, error) {
	return nil, domain.ErrUnsupported
}

type request struct {
	Model           string   `json:"model"`
	Input           []any    `json:"input"`
	MaxOutputTokens *int     `json:"max_output_tokens,omitempty"`
	Store           bool     `json:"store"` // Always false, so OpenAI keeps no conversation state.
	Include         []string `json:"include"`
}

type inputMessage struct {
	Role    domain.Role `json:"role"`
	Content any         `json:"content"`
}

type inputText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type item struct {
	Type    string      `json:"type"`
	Role    domain.Role `json:"role"`
	Content []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	} `json:"content"`
}

type response struct {
	Status string            `json:"status"`
	Output []json.RawMessage `json:"output"`
	Error  *struct {
		Code string `json:"code"`
	} `json:"error"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Usage *struct {
		Input        int `json:"input_tokens"`
		InputDetails struct {
			Cached     int `json:"cached_tokens"`
			CacheWrite int `json:"cache_write_tokens"`
		} `json:"input_tokens_details"`
		Output int `json:"output_tokens"`
		Total  int `json:"total_tokens"`
	} `json:"usage"`
}

func (p *Provider) Complete(ctx context.Context, r domain.Request) (*domain.Response, error) {
	if _, err := providers.Check(ctx, p, r); err != nil {
		return nil, err
	}
	input, err := encode(r.Messages)
	if err != nil {
		return nil, err
	}
	var resp response
	upstreamID, err := p.client.Post(ctx, p.url, request{
		Model: r.Model.Upstream, Input: input, MaxOutputTokens: r.MaxTokens,
		Include: []string{"reasoning.encrypted_content"},
	}, &resp)
	if err != nil {
		return nil, err
	}
	return decode(r, resp, upstreamID)
}

func encode(messages []domain.Message) ([]any, error) {
	input := []any{}
	for _, m := range messages {
		if m.ProviderData != nil {
			items, err := ownItems(m.ProviderData.Data)
			if err != nil {
				return nil, err
			}
			input = append(input, items...)
			continue
		}
		if m.Role == domain.Assistant {
			// Typed parts are for input only. Earlier answers go as a string.
			if texts := upstream.Texts(m); len(texts) > 0 {
				input = append(input, inputMessage{m.Role, strings.Join(texts, "\n")})
			}
			continue
		}
		parts := []inputText{}
		for _, text := range upstream.Texts(m) {
			parts = append(parts, inputText{"input_text", text})
		}
		input = append(input, inputMessage{m.Role, parts})
	}
	return input, nil
}

// ownItems checks output items that a client sent back. Other item types could
// refer to responses or files stored in the operator's account.
func ownItems(data json.RawMessage) ([]any, error) {
	var raw []json.RawMessage
	if json.Unmarshal(data, &raw) != nil || len(raw) == 0 {
		return nil, domain.ErrMessages
	}
	items := make([]any, len(raw))
	for i, r := range raw {
		var it item
		if json.Unmarshal(r, &it) != nil || !(it.Type == "reasoning" || it.Type == "message" && it.Role == domain.Assistant) {
			return nil, domain.ErrMessages
		}
		for _, c := range it.Content {
			if c.Type != "output_text" && c.Type != "refusal" && c.Type != "reasoning_text" {
				return nil, domain.ErrMessages
			}
		}
		items[i] = r
	}
	return items, nil
}

func decode(r domain.Request, resp response, upstreamID string) (*domain.Response, error) {
	var finish domain.FinishReason
	switch resp.Status {
	case "completed":
		finish = domain.Stop
	case "incomplete":
		finish = domain.Unknown
		if d := resp.IncompleteDetails; d != nil && d.Reason == "max_output_tokens" {
			finish = domain.Length
		} else if d != nil && d.Reason == "content_filter" {
			finish = domain.Filtered
		}
	case "failed":
		pe := &domain.ProviderError{Kind: domain.UpstreamFailure, UpstreamID: upstreamID}
		if resp.Error != nil {
			switch resp.Error.Code {
			case "server_error":
				pe.Kind, pe.Retryable = domain.Unavailable, true
			case "rate_limit_exceeded":
				pe.Kind, pe.Retryable = domain.RateLimited, true
			}
		}
		return nil, pe
	default:
		return nil, upstream.Malformed(upstreamID)
	}

	var texts []string
	reasoning := false
	for _, raw := range resp.Output {
		var it item
		if json.Unmarshal(raw, &it) != nil {
			return nil, upstream.Malformed(upstreamID)
		}
		switch it.Type {
		case "reasoning":
			reasoning = true
		case "message":
			for _, c := range it.Content {
				switch c.Type {
				case "output_text":
					texts = append(texts, c.Text)
				case "refusal":
					texts = append(texts, c.Refusal)
					finish = domain.Filtered
				default:
					return nil, upstream.Malformed(upstreamID)
				}
			}
		default:
			// Nothing else was requested, so it cannot be passed on.
			return nil, upstream.Malformed(upstreamID)
		}
	}
	if len(texts) == 0 && finish == domain.Stop {
		return nil, upstream.Malformed(upstreamID)
	}
	var state json.RawMessage
	if reasoning {
		data, err := json.Marshal(resp.Output)
		if err != nil {
			return nil, upstream.Malformed(upstreamID)
		}
		state = data
	}
	var usage domain.Usage
	if u := resp.Usage; u != nil {
		usage = domain.Usage{
			Input: u.Input, Output: u.Output, Total: u.Total,
			CacheRead: u.InputDetails.Cached, CacheWrite: u.InputDetails.CacheWrite,
			Source: domain.Reported,
		}
	}
	if usage.Validate() != nil {
		return nil, upstream.Malformed(upstreamID)
	}
	return upstream.Completion(r, texts, finish, usage, state), nil
}

func classify(f upstream.Failure, pe *domain.ProviderError) error {
	var body struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	// The status alone decides when the body is not in the documented form.
	_ = json.Unmarshal(f.Body, &body)
	switch body.Error.Code {
	case "context_length_exceeded":
		return domain.ErrContextLength
	case "credit_balance_exhausted", "organization_spend_limit_exceeded", "project_spend_limit_exceeded",
		"api_key_spend_limit_exceeded", "organization_usage_limit_exceeded", "insufficient_quota":
		pe.Kind, pe.Retryable = domain.QuotaExhausted, false
	}
	if body.Error.Type == "insufficient_quota" {
		pe.Kind, pe.Retryable = domain.QuotaExhausted, false
	}
	return nil
}
