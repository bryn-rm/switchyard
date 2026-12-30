// Package anthropic adapts the Claude Messages API.
package anthropic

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
	id = "anthropic"
	// BaseURL is the public endpoint.
	BaseURL    = "https://api.anthropic.com"
	apiVersion = "2026-10-21"

	// defaultMaxTokens applies when the client sets no limit, because the API
	// requires one. It includes the model's thinking.
	defaultMaxTokens = 16_000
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
	header := http.Header{"X-Api-Key": {apiKey}, "Anthropic-Version": {apiVersion}}
	return &Provider{baseURL + "/v1/messages", upstream.NewClient(header, "Request-Id", classify)}
}

func (*Provider) ID() string { return id }

type request struct {
	Model     string    `json:"model"`
	MaxTokens int       `json:"max_tokens"`
	System    []block   `json:"system,omitempty"`
	Messages  []message `json:"messages"`
	Stream    bool      `json:"stream,omitempty"`
	Tools     []tool    `json:"tools,omitempty"`
	Choice    *choice   `json:"tool_choice,omitempty"`
}

type tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
	Strict      bool            `json:"strict,omitempty"`
}

type choice struct {
	Type   string `json:"type"`
	Name   string `json:"name,omitempty"`
	Serial bool   `json:"disable_parallel_tool_use,omitempty"`
}

type toolUse struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type toolResult struct {
	Type      string  `json:"type"`
	ToolUseID string  `json:"tool_use_id"`
	Content   []block `json:"content,omitempty"`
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
	Usage      *usage            `json:"usage"`
}

type usage struct {
	Input      int `json:"input_tokens"` // Excludes both cached parts.
	Output     int `json:"output_tokens"`
	CacheRead  int `json:"cache_read_input_tokens"`
	CacheWrite int `json:"cache_creation_input_tokens"`
}

func (u *usage) canonical() domain.Usage {
	if u == nil {
		return domain.Usage{}
	}
	input := u.Input + u.CacheRead + u.CacheWrite
	return domain.Usage{
		Input: input, Output: u.Output, Total: input + u.Output,
		CacheRead: u.CacheRead, CacheWrite: u.CacheWrite,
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
	d := &streamDecoder{request: r, upstreamID: s.RequestID}
	return s.Decode(d.next, nil), nil
}

func (p *Provider) encode(ctx context.Context, r domain.Request) (request, error) {
	if _, err := providers.Check(ctx, p, r); err != nil {
		return request{}, err
	}
	system, rest := upstream.SplitSystem(r.Messages)
	messages, err := encodeMessages(rest)
	if err != nil {
		return request{}, err
	}
	body := request{Model: r.Model.Upstream, MaxTokens: defaultMaxTokens, System: blocks(system), Messages: messages, Choice: encodeChoice(r)}
	if r.MaxTokens != nil {
		body.MaxTokens = *r.MaxTokens
	}
	for _, t := range r.Tools {
		body.Tools = append(body.Tools, tool{t.Name, t.Description, t.Schema(), t.Strict})
	}
	return body, nil
}

func encodeMessages(messages []domain.Message) ([]message, error) {
	out := []message{}
	var results []any // All results of one turn belong in one user message.
	for i, m := range messages {
		if m.Role == domain.Tool {
			results = append(results, toolResult{"tool_result", m.ToolCallID, blocks(upstream.Texts(m))})
			if i+1 == len(messages) || messages[i+1].Role != domain.Tool {
				out = append(out, message{domain.User, results})
				results = nil
			}
			continue
		}
		content, err := encodeContent(m)
		if err != nil {
			return nil, err
		}
		if len(content) == 0 {
			continue // The API rejects an empty assistant message.
		}
		role := m.Role
		if upstream.IsSystem(m) {
			role = domain.System
		}
		out = append(out, message{role, content})
	}
	return out, checkSystemOrder(out)
}

func encodeContent(m domain.Message) ([]any, error) {
	if m.ProviderData != nil {
		return ownBlocks(m.ProviderData.Data)
	}
	var content []any
	for _, b := range blocks(upstream.Texts(m)) {
		content = append(content, b)
	}
	for _, c := range m.ToolCalls {
		input, err := upstream.Object(c.Arguments)
		if err != nil {
			return nil, err
		}
		content = append(content, toolUse{"tool_use", c.ID, c.Name, input})
	}
	return content, nil
}

// checkSystemOrder accepts later instructions only between a user turn and the
// assistant's reply, as the API does. Moving them would change what they apply to.
func checkSystemOrder(messages []message) error {
	for i, m := range messages {
		if m.Role != domain.System {
			continue
		}
		if i == 0 || messages[i-1].Role == domain.Assistant ||
			i+1 < len(messages) && messages[i+1].Role == domain.User {
			return domain.ErrSystemOrder
		}
	}
	return nil
}

func encodeChoice(r domain.Request) *choice {
	if len(r.Tools) == 0 {
		return nil
	}
	switch c := r.ToolChoice; c.Mode {
	case domain.ToolsNone:
		return &choice{Type: "none"}
	case domain.ToolsRequired:
		return &choice{Type: "any", Serial: r.SerialTools}
	case domain.ToolNamed:
		return &choice{Type: "tool", Name: c.Name, Serial: r.SerialTools}
	}
	if r.SerialTools {
		return &choice{Type: "auto", Serial: true}
	}
	return nil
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
func ownBlocks(data json.RawMessage) ([]any, error) {
	var raw []json.RawMessage
	if json.Unmarshal(data, &raw) != nil || len(raw) == 0 {
		return nil, domain.ErrMessages
	}
	content := make([]any, len(raw))
	for i, r := range raw {
		var b block
		if json.Unmarshal(r, &b) != nil {
			return nil, domain.ErrMessages
		}
		switch b.Type {
		case "thinking", "redacted_thinking", "text", "tool_use":
		default:
			return nil, domain.ErrMessages
		}
		content[i] = r
	}
	return content, nil
}

func decode(r domain.Request, resp response, upstreamID string) (*domain.Response, error) {
	if resp.Role != domain.Assistant || resp.StopReason == "" {
		return nil, upstream.Malformed(upstreamID)
	}
	finish := finishReason(resp.StopReason)
	texts, calls, thinking, ok := readBlocks(resp.Content)
	if !ok || finish == domain.ToolCalls && len(calls) == 0 {
		return nil, upstream.Malformed(upstreamID)
	}
	var state json.RawMessage
	if thinking && complete(calls) {
		data, err := json.Marshal(resp.Content)
		if err != nil {
			return nil, upstream.Malformed(upstreamID)
		}
		state = data
	}
	counts := resp.Usage.canonical()
	if counts.Validate() != nil {
		return nil, upstream.Malformed(upstreamID)
	}
	// An empty answer is valid here, unlike with the other providers.
	return upstream.Completion(r, texts, calls, finish, counts, state), nil
}

func finishReason(stop string) domain.FinishReason {
	switch stop {
	case "end_turn", "stop_sequence":
		return domain.Stop
	case "max_tokens", "model_context_window_exceeded":
		return domain.Length
	case "tool_use":
		return domain.ToolCalls
	case "refusal":
		return domain.Filtered
	}
	return domain.Unknown
}

// readBlocks separates the answer's content. It is not ok if a block is
// invalid or was not requested, since that cannot be passed on.
func readBlocks(content []json.RawMessage) (texts []string, calls []domain.ToolCall, thinking, ok bool) {
	for _, raw := range content {
		var b struct {
			block
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		}
		if json.Unmarshal(raw, &b) != nil {
			return nil, nil, false, false
		}
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "thinking", "redacted_thinking":
			thinking = true
		case "tool_use":
			if b.ID == "" || b.Name == "" {
				return nil, nil, false, false
			}
			calls = append(calls, domain.ToolCall{ID: b.ID, Name: b.Name, Arguments: string(b.Input)})
		default:
			return nil, nil, false, false
		}
	}
	return texts, calls, thinking, true
}

// streamDecoder collects the content blocks, because signed thinking has to
// come back as part of the whole message.
type streamDecoder struct {
	request    domain.Request
	upstreamID string
	resp       response
	open       *openBlock
	calls      int
	held       int
}

type openBlock struct {
	kind   string
	fields map[string]json.RawMessage
	// text grows by fragments of the block's own text, thinking or input.
	text, signature strings.Builder
}

type event struct {
	Type    string                     `json:"type"`
	Message response                   `json:"message"`
	Block   map[string]json.RawMessage `json:"content_block"`
	Delta   delta                      `json:"delta"`
	Usage   json.RawMessage            `json:"usage"`
	Error   struct {
		Type string `json:"type"`
	} `json:"error"`
}

type delta struct {
	Text        string `json:"text"`
	Thinking    string `json:"thinking"`
	Signature   string `json:"signature"`
	PartialJSON string `json:"partial_json"`
	StopReason  string `json:"stop_reason"`
}

func (d *streamDecoder) next(data []byte) ([]domain.StreamEvent, error) {
	malformed := upstream.Malformed(d.upstreamID)
	if d.held += len(data); d.held > upstream.MaxHeld {
		return nil, malformed
	}
	var e event
	if json.Unmarshal(data, &e) != nil {
		return nil, malformed
	}
	if d.resp.Role == "" && e.Type != "message_start" && e.Type != "error" && e.Type != "ping" {
		return nil, malformed
	}
	switch e.Type {
	case "":
		return nil, malformed
	case "message_start":
		d.resp = e.Message
	case "content_block_start":
		return d.start(e.Block)
	case "content_block_delta":
		return d.extend(e.Delta)
	case "content_block_stop":
		return d.stop()
	case "message_delta":
		// There can be several of these, and not each has to give the reason.
		if e.Delta.StopReason != "" {
			d.resp.StopReason = e.Delta.StopReason
		}
		// These counts are totals, and replace those from the start.
		if len(e.Usage) > 0 && json.Unmarshal(e.Usage, &d.resp.Usage) != nil {
			return nil, malformed
		}
	case "message_stop":
		return d.finish()
	case "error":
		return nil, failure(e.Error.Type, d.upstreamID)
	}
	return nil, nil
}

// extend adds a fragment to the open block.
func (d *streamDecoder) extend(f delta) ([]domain.StreamEvent, error) {
	b := d.open
	if b == nil {
		return nil, upstream.Malformed(d.upstreamID)
	}
	b.signature.WriteString(f.Signature)
	b.text.WriteString(f.Text + f.Thinking + f.PartialJSON)
	if f.PartialJSON != "" {
		return upstream.CallEvent(domain.ToolCallDelta{Index: d.calls - 1, Arguments: f.PartialJSON}), nil
	}
	return upstream.TextEvent(f.Text), nil
}

func (d *streamDecoder) finish() ([]domain.StreamEvent, error) {
	// A call that was cut short can stay open, but never one to be run.
	if d.open != nil && d.resp.StopReason == "tool_use" {
		return nil, upstream.Malformed(d.upstreamID)
	}
	resp, err := decode(d.request, d.resp, d.upstreamID)
	if err != nil {
		return nil, err
	}
	if d.open != nil {
		// The client has seen part of a block that the collected message
		// lacks, so the two would disagree as history.
		resp.Choices[0].Message.ProviderData = nil
	}
	return upstream.Finished(resp), nil
}

func (d *streamDecoder) start(fields map[string]json.RawMessage) ([]domain.StreamEvent, error) {
	var kind, id, name string
	json.Unmarshal(fields["type"], &kind)
	b := &openBlock{kind: kind, fields: fields}
	if d.open != nil || kind == "" {
		return nil, upstream.Malformed(d.upstreamID)
	}
	d.open = b
	if kind != "tool_use" {
		return nil, nil
	}
	json.Unmarshal(fields["id"], &id)
	json.Unmarshal(fields["name"], &name)
	d.calls++
	return upstream.CallEvent(domain.ToolCallDelta{Index: d.calls - 1, ID: id, Name: name}), nil
}

func (d *streamDecoder) stop() ([]domain.StreamEvent, error) {
	b := d.open
	if b == nil {
		return nil, upstream.Malformed(d.upstreamID)
	}
	d.open = nil
	var events []domain.StreamEvent
	quoted, _ := json.Marshal(b.text.String())
	switch b.kind {
	case "text", "thinking":
		b.fields[b.kind] = quoted
		if b.signature.Len() > 0 {
			b.fields["signature"], _ = json.Marshal(b.signature.String())
		}
	case "tool_use":
		input, err := upstream.Object(b.text.String())
		if err != nil {
			// Cut short. Such a call cannot be sent back, so this block is
			// only a placeholder and the message has no provider data.
			input = json.RawMessage("null")
		} else if b.text.Len() == 0 {
			events = upstream.CallEvent(domain.ToolCallDelta{Index: d.calls - 1, Arguments: "{}"})
		}
		b.fields["input"] = input
	}
	raw, err := json.Marshal(b.fields)
	if err != nil {
		return nil, upstream.Malformed(d.upstreamID)
	}
	d.resp.Content = append(d.resp.Content, raw)
	return events, nil
}

// failure classifies an error event, which has no HTTP status of its own.
func failure(kind, upstreamID string) error {
	pe := &domain.ProviderError{Kind: domain.UpstreamFailure, UpstreamID: upstreamID}
	switch kind {
	case "overloaded_error", "api_error":
		pe.Kind, pe.Retryable = domain.Unavailable, true
	case "rate_limit_error":
		pe.Kind, pe.Retryable = domain.RateLimited, true
	case "timeout_error":
		pe.Kind, pe.Retryable = domain.Timeout, true
	case "authentication_error":
		pe.Kind = domain.AuthFailed
	case "permission_error":
		pe.Kind = domain.Forbidden
	case "billing_error":
		pe.Kind = domain.QuotaExhausted
	case "invalid_request_error":
		pe.Kind = domain.Rejected
	}
	return pe
}

// complete reports whether every call can be sent back.
func complete(calls []domain.ToolCall) bool {
	for _, c := range calls {
		if _, err := upstream.Object(c.Arguments); err != nil {
			return false
		}
	}
	return true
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
