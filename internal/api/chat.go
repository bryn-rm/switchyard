package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
)

const (
	maxBodyBytes  = 1 << 20
	uploadTimeout = 10 * time.Second
	writeTimeout  = 10 * time.Second
)

type chatRequest struct {
	Model               string          `json:"model"`
	Messages            []chatMessage   `json:"messages"`
	Temperature         *float64        `json:"temperature"`
	MaxTokens           *int            `json:"max_tokens"`
	MaxCompletionTokens *int            `json:"max_completion_tokens"`
	Stream              bool            `json:"stream"`
	StreamOptions       *streamOptions  `json:"stream_options"`
	Tools               []chatTool      `json:"tools"`
	ToolChoice          json.RawMessage `json:"tool_choice"`
	ParallelToolCalls   *bool           `json:"parallel_tool_calls"`
	N                   *int            `json:"n"`
}

type chatMessage struct {
	Role         domain.Role     `json:"role"`
	Content      json.RawMessage `json:"content"`
	ToolCalls    []chatToolCall  `json:"tool_calls"`
	ToolCallID   *string         `json:"tool_call_id"`
	ProviderData *providerData   `json:"provider_data"`

	// Clients that replay a dumped response send these as null.
	Refusal      json.RawMessage `json:"refusal"`
	Annotations  json.RawMessage `json:"annotations"`
	Audio        json.RawMessage `json:"audio"`
	FunctionCall json.RawMessage `json:"function_call"`
	Parsed       json.RawMessage `json:"parsed"`

	// Name repeats the function's name on tool messages. The call ID already
	// identifies it.
	Name *string `json:"name"`
}

// providerData is a Switchyard extension to the assistant message. Clients
// return it unchanged so that the provider can resume its own state.
type providerData struct {
	Provider string          `json:"provider"`
	Data     json.RawMessage `json:"data"`
}

const (
	errBadJSON           domain.RequestError = "invalid JSON or unsupported request field"
	errConflictingLimits domain.RequestError = "specify only one of max_tokens and max_completion_tokens"
	errBody              domain.RequestError = "could not read the request body"
	errStreamOptions     domain.RequestError = "stream_options requires stream"
)

// present treats an explicit null as an omitted field.
func present(raw json.RawMessage) bool { return raw != nil && string(raw) != "null" }

func decode(data []byte, target any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(target) != nil || d.Decode(new(any)) != io.EOF {
		return errBadJSON
	}
	return nil
}

// parseRequest also reports whether a stream should end with its usage.
func parseRequest(data []byte) (req domain.Request, usage bool, err error) {
	var wire chatRequest
	if err := decode(data, &wire); err != nil {
		return req, false, err
	}
	req.RequestedModel = wire.Model
	if wire.MaxTokens != nil && wire.MaxCompletionTokens != nil {
		return req, false, errConflictingLimits
	}
	if wire.MaxCompletionTokens != nil {
		wire.MaxTokens = wire.MaxCompletionTokens
	}
	if wire.N != nil && *wire.N != 1 {
		return req, false, domain.ErrUnsupported
	}
	if wire.StreamOptions != nil && !wire.Stream {
		return req, false, errStreamOptions
	}
	req.Temperature, req.MaxTokens, req.Stream = wire.Temperature, wire.MaxTokens, wire.Stream
	if err := parseTools(wire, &req); err != nil {
		return req, false, err
	}
	for _, m := range wire.Messages {
		// Other providers' replies can include an empty annotations list.
		annotated := present(m.Annotations) && string(m.Annotations) != "[]"
		if annotated || present(m.Refusal) || present(m.Audio) || present(m.FunctionCall) || present(m.Parsed) ||
			m.Name != nil && m.Role != domain.Tool {
			return req, false, domain.ErrUnsupported
		}
		content, err := parseContent(m.Content)
		if err != nil {
			return req, false, err
		}
		msg := domain.Message{Role: m.Role, Content: content}
		if msg.ToolCalls, err = parseToolCalls(m.ToolCalls); err != nil {
			return req, false, err
		}
		if m.ToolCallID != nil {
			msg.ToolCallID = *m.ToolCallID
		}
		if d := m.ProviderData; d != nil {
			msg.ProviderData = &domain.ProviderData{Provider: d.Provider, Data: d.Data}
		}
		req.Messages = append(req.Messages, msg)
	}
	return req, wire.StreamOptions != nil && wire.StreamOptions.IncludeUsage, nil
}

// parseContent accepts a string or an array of text blocks. A missing or null
// content and an empty array produce no blocks, which the domain accepts only
// beside tool calls.
func parseContent(raw json.RawMessage) ([]domain.ContentBlock, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if raw[0] != '[' {
		var text *string
		if json.Unmarshal(raw, &text) != nil {
			return nil, domain.ErrMessages
		}
		if text == nil {
			return nil, nil
		}
		return []domain.ContentBlock{{Type: "text", Text: *text}}, nil
	}

	// Read only the types first. Other block types have their own fields, and
	// should be reported as unsupported rather than malformed.
	var types []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &types) != nil {
		return nil, domain.ErrMessages
	}
	for _, b := range types {
		if b.Type == "" {
			return nil, domain.ErrMessages
		}
		if b.Type != "text" {
			return nil, domain.ErrUnsupported
		}
	}
	var blocks []struct {
		Type string  `json:"type"`
		Text *string `json:"text"`
	}
	if err := decode(raw, &blocks); err != nil {
		return nil, err
	}
	content := make([]domain.ContentBlock, 0, len(blocks))
	for _, b := range blocks {
		if b.Text == nil {
			return nil, domain.ErrMessages
		}
		content = append(content, domain.ContentBlock{Type: b.Type, Text: *b.Text})
	}
	return content, nil
}

// acceptJSON refuses other content types. Requiring the header also stops web
// pages from calling a local gateway without a CORS preflight.
func (x *exchange) acceptJSON(r *http.Request) bool {
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		x.error(http.StatusUnsupportedMediaType, invalidRequest, "unsupported_media_type", "Expected application/json.")
	}
	return media == "application/json"
}

func (s server) chat(x *exchange, r *http.Request) {
	if !x.acceptJSON(r) {
		return
	}

	// The server's write timeout starts before the body arrives. Restart it for
	// each stage so a slow upload or completion can still get a response.
	// Errors mean the writer has no deadlines, as in handler tests.
	conn := http.NewResponseController(x)
	conn.SetReadDeadline(time.Now().Add(s.uploadTimeout))
	conn.SetWriteDeadline(time.Now().Add(s.uploadTimeout + s.writeTimeout))
	data, err := io.ReadAll(http.MaxBytesReader(x, r.Body, maxBodyBytes))
	if err != nil {
		var large *http.MaxBytesError
		switch {
		case errors.As(err, &large):
			x.error(http.StatusRequestEntityTooLarge, invalidRequest, "request_too_large", "Request exceeds 1 MiB.")
		case errors.Is(err, os.ErrDeadlineExceeded):
			x.error(http.StatusRequestTimeout, invalidRequest, "request_timeout", "Timed out reading the request body.")
		default:
			x.fail(errBody)
		}
		return
	}
	conn.SetWriteDeadline(time.Now().Add(s.RequestTimeout + s.writeTimeout))

	req, usage, err := parseRequest(data)
	x.requestedModel = req.RequestedModel
	if err != nil {
		x.fail(err)
		return
	}
	req.RequestID, req.Caller = x.id, x.caller
	ctx, cancel := context.WithTimeout(r.Context(), s.RequestTimeout)
	defer cancel()
	if req.Stream {
		s.stream(ctx, x, req, usage)
		return
	}
	resp, err := s.Completer.Complete(ctx, req)
	if err != nil {
		x.fail(err)
		return
	}
	writeCompletion(x, resp)
}

func writeCompletion(x *exchange, resp *domain.Response) {
	// Reject malformed results before committing an HTTP success response.
	invalid := &domain.ProviderError{Kind: domain.UpstreamFailure}
	if resp == nil || resp.Model == "" || len(resp.Choices) != 1 || resp.Usage.Validate() != nil {
		x.fail(invalid)
		return
	}
	choice := resp.Choices[0]
	calls := choice.Message.ToolCalls
	if choice.Message.Role != domain.Assistant || !deliverable(choice.FinishReason) || choice.FinishReason == domain.ToolCalls && len(calls) == 0 {
		x.fail(invalid)
		return
	}
	var content strings.Builder
	for _, b := range choice.Message.Content {
		if b.Type != "text" {
			x.fail(invalid)
			return
		}
		content.WriteString(b.Text)
	}
	message := map[string]any{"role": choice.Message.Role, "content": content.String()}
	if len(calls) > 0 {
		if content.Len() == 0 {
			message["content"] = nil
		}
		wire := make([]chatToolCall, len(calls))
		for i, c := range calls {
			wire[i] = chatToolCall{ID: c.ID, Type: "function", Function: chatFunctionCall{Name: c.Name, Arguments: c.Arguments}}
		}
		message["tool_calls"] = wire
	}
	if d := choice.Message.ProviderData; d != nil {
		if !validData(d) {
			x.fail(invalid)
			return
		}
		message["provider_data"] = providerData{Provider: d.Provider, Data: d.Data}
	}
	result := map[string]any{
		"id":      x.completionID(),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   resp.Model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       message,
			"finish_reason": choice.FinishReason,
		}},
	}
	if u := resp.Usage; u.Source != domain.UsageUnknown {
		result["usage"] = wireUsage(u)
	}
	writeJSON(x, http.StatusOK, result)
}

func (x *exchange) completionID() string { return "chatcmpl-" + x.id }

// deliverable reports whether the public format can express the outcome.
func deliverable(r domain.FinishReason) bool {
	switch r {
	case domain.Stop, domain.Length, domain.ToolCalls, domain.Filtered:
		return true
	}
	return false
}

func validData(d *domain.ProviderData) bool { return d.Provider != "" && json.Valid(d.Data) }

func wireUsage(u domain.Usage) map[string]any {
	usage := map[string]any{"prompt_tokens": u.Input, "completion_tokens": u.Output, "total_tokens": u.Total}
	if u.CacheRead > 0 {
		usage["prompt_tokens_details"] = map[string]int{"cached_tokens": u.CacheRead}
	}
	return usage
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}
