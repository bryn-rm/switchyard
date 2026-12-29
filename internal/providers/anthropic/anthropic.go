// Package anthropic adapts the Claude Messages API.
package anthropic

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
	"github.com/bryn-rm/switchyard/internal/providers/upstream"
)

const (
	id = "anthropic"
	// BaseURL is the public endpoint.
	BaseURL    = "https://api.anthropic.com"
	apiVersion = "2026-10-21"

	// defaultMaxTokens applies when the client sets no limit, because the API
	// requires one. It includes the model's thinking.
	defaultMaxTokens = 16_000
)

// implemented lists what this adapter can translate so far.
var implemented = domain.Capabilities{Text: true}

type Provider struct {
	url    string
	client *upstream.Client
}

func New(baseURL, apiKey string) *Provider {
	header := http.Header{"X-Api-Key": {apiKey}, "Anthropic-Version": {apiVersion}}
	return &Provider{baseURL + "/v1/messages", upstream.NewClient(header, "Request-Id", classify)}
}

func (*Provider) ID() string { return id }

func (*Provider) Stream(context.Context, domain.Request) (providers.Stream, error) {
	return nil, domain.ErrUnsupported
}

type request struct {
	Model     string    `json:"model"`
	MaxTokens int       `json:"max_tokens"`
	System    []block   `json:"system,omitempty"`
	Messages  []message `json:"messages"`
}

type message struct {
	Role    domain.Role `json:"role"`
	Content any         `json:"content"`
}

type block struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type response struct {
	Role       domain.Role       `json:"role"`
	Content    []json.RawMessage `json:"content"`
	StopReason string            `json:"stop_reason"`
	Usage      *struct {
		Input      int `json:"input_tokens"` // Excludes both cached parts.
		Output     int `json:"output_tokens"`
		CacheRead  int `json:"cache_read_input_tokens"`
		CacheWrite int `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

func (p *Provider) Complete(ctx context.Context, r domain.Request) (*domain.Response, error) {
	if _, err := providers.Check(ctx, p, r); err != nil {
		return nil, err
	}
	body, err := encode(r)
	if err != nil {
		return nil, err
	}
	var resp response
	upstreamID, err := p.client.Post(ctx, p.url, body, &resp)
	if err != nil {
		return nil, err
	}
	return decode(r, resp, upstreamID)
}

func encode(r domain.Request) (request, error) {
	system, rest := upstream.SplitSystem(r.Messages)
	body := request{Model: r.Model.Upstream, MaxTokens: defaultMaxTokens, System: blocks(system), Messages: []message{}}
	if r.MaxTokens != nil {
		body.MaxTokens = *r.MaxTokens
	}
	for _, m := range rest {
		out := message{Role: m.Role}
		if upstream.IsSystem(m) {
			out.Role = domain.System
		}
		if m.ProviderData != nil {
			content, err := ownBlocks(m.ProviderData.Data)
			if err != nil {
				return request{}, err
			}
			out.Content = content
		} else if texts := upstream.Texts(m); len(texts) > 0 {
			out.Content = blocks(texts)
		} else {
			continue // The API rejects an empty assistant message.
		}
		body.Messages = append(body.Messages, out)
	}
	// Later instructions are accepted only between a user turn and the
	// assistant's reply. Moving them would change what they apply to.
	for i, m := range body.Messages {
		if m.Role != domain.System {
			continue
		}
		if i == 0 || body.Messages[i-1].Role == domain.Assistant ||
			i+1 < len(body.Messages) && body.Messages[i+1].Role == domain.User {
			return request{}, domain.ErrSystemOrder
		}
	}
	return body, nil
}

func blocks(texts []string) []block {
	var out []block
	for _, text := range texts {
		out = append(out, block{"text", text})
	}
	return out
}

// ownBlocks checks assistant content that a client sent back. Thinking blocks
// are signed, so they pass through unchanged.
func ownBlocks(data json.RawMessage) ([]json.RawMessage, error) {
	var raw []json.RawMessage
	if json.Unmarshal(data, &raw) != nil || len(raw) == 0 {
		return nil, domain.ErrMessages
	}
	for _, r := range raw {
		var b block
		if json.Unmarshal(r, &b) != nil {
			return nil, domain.ErrMessages
		}
		switch b.Type {
		case "thinking", "redacted_thinking", "text":
		default:
			return nil, domain.ErrMessages
		}
	}
	return raw, nil
}

func decode(r domain.Request, resp response, upstreamID string) (*domain.Response, error) {
	if resp.Role != domain.Assistant || resp.StopReason == "" {
		return nil, upstream.Malformed(upstreamID)
	}
	finish := domain.Unknown
	switch resp.StopReason {
	case "end_turn", "stop_sequence":
		finish = domain.Stop
	case "max_tokens", "model_context_window_exceeded":
		finish = domain.Length
	case "refusal":
		finish = domain.Filtered
	}

	var texts []string
	thinking := false
	for _, raw := range resp.Content {
		var b block
		if json.Unmarshal(raw, &b) != nil {
			return nil, upstream.Malformed(upstreamID)
		}
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "thinking", "redacted_thinking":
			thinking = true
		default:
			// Nothing else was requested, so it cannot be passed on.
			return nil, upstream.Malformed(upstreamID)
		}
	}
	var state json.RawMessage
	if thinking {
		data, err := json.Marshal(resp.Content)
		if err != nil {
			return nil, upstream.Malformed(upstreamID)
		}
		state = data
	}
	var usage domain.Usage
	if u := resp.Usage; u != nil {
		input := u.Input + u.CacheRead + u.CacheWrite
		usage = domain.Usage{
			Input: input, Output: u.Output, Total: input + u.Output,
			CacheRead: u.CacheRead, CacheWrite: u.CacheWrite,
			Source: domain.Reported,
		}
	}
	if usage.Validate() != nil {
		return nil, upstream.Malformed(upstreamID)
	}
	// An empty answer is valid here, unlike with the other providers.
	return upstream.Completion(r, texts, finish, usage, state), nil
}

func classify(f upstream.Failure, pe *domain.ProviderError) error {
	var body struct {
		Error struct {
			Type    string `json:"type"`
			Details struct {
				ErrorCode string `json:"error_code"`
			} `json:"details"`
		} `json:"error"`
	}
	// The status alone decides when the body is not in the documented form.
	_ = json.Unmarshal(f.Body, &body)
	if body.Error.Type == "timeout_error" {
		pe.Kind, pe.Retryable = domain.Timeout, true
	}
	if body.Error.Details.ErrorCode == "enforced_spend_limit_reached" {
		pe.Kind, pe.Retryable = domain.QuotaExhausted, false
	}
	return nil
}
