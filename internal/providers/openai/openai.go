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
var implemented = domain.Capabilities{
	Text: true, Streaming: true, Tools: true, ForcedTools: true, StrictTools: true, SerialTools: true,
}

type Provider struct {
	url    string
	client *upstream.Client
}

func New(baseURL, apiKey string) *Provider {
	header := http.Header{"Authorization": {"Bearer " + apiKey}}
	return &Provider{baseURL + "/v1/responses", upstream.NewClient(header, "X-Request-Id", classify)}
}

func (*Provider) ID() string { return id }

type request struct {
	Model           string   `json:"model"`
	Input           []any    `json:"input"`
	MaxOutputTokens *int     `json:"max_output_tokens,omitempty"`
	Store           bool     `json:"store"` // Always false, so OpenAI keeps no conversation state.
	Include         []string `json:"include"`
	Stream          bool     `json:"stream,omitempty"`
	Tools           []tool   `json:"tools,omitempty"`
	ToolChoice      any      `json:"tool_choice,omitempty"`
	ParallelCalls   *bool    `json:"parallel_tool_calls,omitempty"`
}

type tool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      bool            `json:"strict"` // This API assumes true when it is missing.
}

type functionCall struct {
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type functionOutput struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output string `json:"output"`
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
	Type  string      `json:"type"`
	Role  domain.Role `json:"role"`
	Phase string      `json:"phase"`

	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`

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
	Usage *usageCounts `json:"usage"`
}

type usageCounts struct {
	Input        int `json:"input_tokens"`
	InputDetails struct {
		Cached     int `json:"cached_tokens"`
		CacheWrite int `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
	Output int `json:"output_tokens"`
	Total  int `json:"total_tokens"`
}

func (u *usageCounts) canonical() domain.Usage {
	if u == nil {
		return domain.Usage{}
	}
	return domain.Usage{
		Input: u.Input, Output: u.Output, Total: u.Total,
		CacheRead: u.InputDetails.Cached, CacheWrite: u.InputDetails.CacheWrite,
		Source: domain.Reported,
	}
}

func (p *Provider) Complete(ctx context.Context, r domain.Request) (*domain.Response, error) {
	body, err := p.encode(ctx, r)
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

func (p *Provider) Stream(ctx context.Context, r domain.Request) (domain.Stream, error) {
	body, err := p.encode(ctx, r)
	if err != nil {
		return nil, err
	}
	body.Stream = true
	s, err := p.client.Open(ctx, p.url, body, upstream.SSE)
	if err != nil {
		return nil, err
	}
	d := &streamDecoder{request: r, upstreamID: s.RequestID, calls: map[int]int{}}
	return s.Decode(d.next, nil), nil
}

func (p *Provider) encode(ctx context.Context, r domain.Request) (request, error) {
	if _, err := providers.Check(ctx, p, r); err != nil {
		return request{}, err
	}
	input, err := encodeInput(r.Messages)
	if err != nil {
		return request{}, err
	}
	body := request{
		Model: r.Model.Upstream, Input: input, MaxOutputTokens: r.MaxTokens,
		Include: []string{"reasoning.encrypted_content"},
	}
	for _, t := range r.Tools {
		body.Tools = append(body.Tools, tool{"function", t.Name, t.Description, t.Schema(), t.Strict})
	}
	if len(r.Tools) == 0 {
		return body, nil
	}
	switch c := r.ToolChoice; c.Mode {
	case domain.ToolNamed:
		body.ToolChoice = map[string]string{"type": "function", "name": c.Name}
	case domain.ToolsNone, domain.ToolsRequired:
		body.ToolChoice = string(c.Mode)
	}
	if r.SerialTools {
		body.ParallelCalls = new(bool)
	}
	return body, nil
}

func encodeInput(messages []domain.Message) ([]any, error) {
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
			for _, c := range m.ToolCalls {
				input = append(input, functionCall{"function_call", c.ID, c.Name, c.Arguments})
			}
			continue
		}
		if m.Role == domain.Tool {
			input = append(input, functionOutput{"function_call_output", m.ToolCallID, strings.Join(upstream.Texts(m), "\n")})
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
		if json.Unmarshal(r, &it) != nil || !(it.Type == "reasoning" || it.Type == "function_call" || it.Type == "message" && it.Role == domain.Assistant) {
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
	finish, err := outcome(resp, upstreamID)
	if err != nil {
		return nil, err
	}
	out, ok := readOutput(resp.Output)
	if !ok || len(out.texts) == 0 && len(out.calls) == 0 && finish == domain.Stop {
		return nil, upstream.Malformed(upstreamID)
	}
	if out.refused {
		finish = domain.Filtered
	}
	var state json.RawMessage
	if out.stateful {
		if state, err = json.Marshal(resp.Output); err != nil {
			return nil, upstream.Malformed(upstreamID)
		}
	}
	counts := resp.Usage.canonical()
	if counts.Validate() != nil {
		return nil, upstream.Malformed(upstreamID)
	}
	return upstream.Completion(r, out.texts, out.calls, finish, counts, state), nil
}

// outcome reads how the response ended, whatever it contains.
func outcome(resp response, upstreamID string) (domain.FinishReason, error) {
	switch resp.Status {
	case "completed":
		return domain.Stop, nil
	case "incomplete":
		if d := resp.IncompleteDetails; d != nil && d.Reason == "max_output_tokens" {
			return domain.Length, nil
		} else if d != nil && d.Reason == "content_filter" {
			return domain.Filtered, nil
		}
		return domain.Unknown, nil
	case "failed":
		code := ""
		if resp.Error != nil {
			code = resp.Error.Code
		}
		return "", failure(code, upstreamID)
	}
	return "", upstream.Malformed(upstreamID)
}

type output struct {
	texts   []string
	calls   []domain.ToolCall
	refused bool
	// Reasoning must come back for later turns, and so must the label that
	// separates commentary before a tool call from the final answer.
	stateful bool
}

// readOutput separates the answer's items. It is not ok if one is invalid or
// was not requested, since that cannot be passed on.
func readOutput(items []json.RawMessage) (out output, ok bool) {
	for _, raw := range items {
		var it item
		if json.Unmarshal(raw, &it) != nil {
			return output{}, false
		}
		switch it.Type {
		case "reasoning":
			out.stateful = true
		case "function_call":
			if it.CallID == "" || it.Name == "" {
				return output{}, false
			}
			out.calls = append(out.calls, domain.ToolCall{ID: it.CallID, Name: it.Name, Arguments: it.Arguments})
		case "message":
			out.stateful = out.stateful || it.Phase == "commentary"
			if !out.addMessage(it) {
				return output{}, false
			}
		default:
			return output{}, false
		}
	}
	return out, true
}

func (o *output) addMessage(it item) bool {
	for _, c := range it.Content {
		switch c.Type {
		case "output_text":
			o.texts = append(o.texts, c.Text)
		case "refusal":
			o.texts = append(o.texts, c.Refusal)
			o.refused = true
		default:
			return false
		}
	}
	return true
}

// failure classifies an error reported after a successful HTTP status.
func failure(code, upstreamID string) error {
	pe := &domain.ProviderError{Kind: domain.UpstreamFailure, UpstreamID: upstreamID}
	switch code {
	case "server_error", "server_is_overloaded":
		pe.Kind, pe.Retryable = domain.Unavailable, true
	case "rate_limit_exceeded", "slow_down":
		pe.Kind, pe.Retryable = domain.RateLimited, true
	case "context_length_exceeded":
		return domain.ErrContextLength
	}
	if accountLimit(code) {
		pe.Kind = domain.QuotaExhausted
	}
	return pe
}

func accountLimit(code string) bool {
	switch code {
	case "credit_balance_exhausted", "organization_spend_limit_exceeded", "project_spend_limit_exceeded",
		"api_key_spend_limit_exceeded", "organization_usage_limit_exceeded", "insufficient_quota":
		return true
	}
	return false
}

// streamDecoder translates typed events. The closing event repeats the whole
// response, so it alone decides the outcome, usage and provider data.
type streamDecoder struct {
	request    domain.Request
	upstreamID string
	calls      map[int]int // Output index to tool call index.
}

func (d *streamDecoder) next(data []byte) ([]domain.StreamEvent, error) {
	var e struct {
		Type        string   `json:"type"`
		Delta       string   `json:"delta"`
		OutputIndex int      `json:"output_index"`
		Item        item     `json:"item"`
		Response    response `json:"response"`
		Code        string   `json:"code"`
	}
	if json.Unmarshal(data, &e) != nil {
		return nil, upstream.Malformed(d.upstreamID)
	}
	switch e.Type {
	case "":
		return nil, upstream.Malformed(d.upstreamID)
	case "response.output_text.delta", "response.refusal.delta":
		return upstream.TextEvent(e.Delta), nil
	case "response.output_item.added":
		if e.Item.Type != "function_call" {
			return nil, nil
		}
		index := len(d.calls)
		d.calls[e.OutputIndex] = index
		return upstream.CallEvent(domain.ToolCallDelta{Index: index, ID: e.Item.CallID, Name: e.Item.Name, Arguments: e.Item.Arguments}), nil
	case "response.function_call_arguments.delta":
		index, ok := d.calls[e.OutputIndex]
		if !ok {
			return nil, upstream.Malformed(d.upstreamID)
		}
		if e.Delta == "" {
			return nil, nil
		}
		return upstream.CallEvent(domain.ToolCallDelta{Index: index, Arguments: e.Delta}), nil
	case "response.completed", "response.incomplete", "response.failed":
		resp, err := decode(d.request, e.Response, d.upstreamID)
		if err != nil {
			return nil, err
		}
		return upstream.Finished(resp), nil
	case "error":
		return nil, failure(e.Code, d.upstreamID)
	}
	return nil, nil // Progress and repeated content.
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
	if body.Error.Code == "context_length_exceeded" {
		return domain.ErrContextLength
	}
	if accountLimit(body.Error.Code) || body.Error.Type == "insufficient_quota" {
		pe.Kind, pe.Retryable = domain.QuotaExhausted, false
	}
	return nil
}
