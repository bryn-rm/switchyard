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
	Tools               json.RawMessage `json:"tools"`
	N                   *int            `json:"n"`
}

type chatMessage struct {
	Role         domain.Role     `json:"role"`
	Content      json.RawMessage `json:"content"`
	ToolCalls    json.RawMessage `json:"tool_calls"`
	ToolCallID   *string         `json:"tool_call_id"`
	ProviderData *providerData   `json:"provider_data"`

	// Clients that replay a dumped response send these as null.
	Refusal      json.RawMessage `json:"refusal"`
	Annotations  json.RawMessage `json:"annotations"`
	Audio        json.RawMessage `json:"audio"`
	FunctionCall json.RawMessage `json:"function_call"`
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

func parseRequest(data []byte) (domain.Request, error) {
	var wire chatRequest
	var req domain.Request
	if err := decode(data, &wire); err != nil {
		return req, err
	}
	req.RequestedModel = wire.Model
	if wire.MaxTokens != nil && wire.MaxCompletionTokens != nil {
		return req, errConflictingLimits
	}
	if wire.MaxCompletionTokens != nil {
		wire.MaxTokens = wire.MaxCompletionTokens
	}
	if wire.Stream || present(wire.Tools) || (wire.N != nil && *wire.N != 1) {
		return req, domain.ErrUnsupported
	}
	req.Temperature, req.MaxTokens = wire.Temperature, wire.MaxTokens
	for _, m := range wire.Messages {
		// Other providers' replies can include an empty annotations list.
		annotated := present(m.Annotations) && string(m.Annotations) != "[]"
		if m.Role == domain.Tool || m.ToolCallID != nil || annotated ||
			present(m.ToolCalls) || present(m.Refusal) || present(m.Audio) || present(m.FunctionCall) {
			return req, domain.ErrUnsupported
		}
		content, err := parseContent(m.Content)
		if err != nil {
			return req, err
		}
		msg := domain.Message{Role: m.Role, Content: content}
		if d := m.ProviderData; d != nil {
			msg.ProviderData = &domain.ProviderData{Provider: d.Provider, Data: d.Data}
		}
		req.Messages = append(req.Messages, msg)
	}
	return req, nil
}

// parseContent accepts a string or an array of text blocks. Null and an empty
// array produce no blocks, which the domain rejects.
func parseContent(raw json.RawMessage) ([]domain.ContentBlock, error) {
	if len(raw) == 0 || raw[0] != '[' {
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

func (s server) chat(x *exchange, r *http.Request) {
	// Requiring the header also stops web pages from calling a local gateway
	// without a CORS preflight.
	if media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); media != "application/json" {
		x.error(415, "invalid_request_error", "unsupported_media_type", "Expected application/json.")
		return
	}

	// The server's write timeout starts before the body arrives. Restart it for
	// each stage so a slow upload or completion can still get a response.
	// Errors mean the writer has no deadlines, as in handler tests.
	conn := http.NewResponseController(x)
	conn.SetReadDeadline(time.Now().Add(s.uploadTimeout))
	conn.SetWriteDeadline(time.Now().Add(s.uploadTimeout + writeTimeout))
	data, err := io.ReadAll(http.MaxBytesReader(x, r.Body, maxBodyBytes))
	if err != nil {
		var large *http.MaxBytesError
		switch {
		case errors.As(err, &large):
			x.error(413, "invalid_request_error", "request_too_large", "Request exceeds 1 MiB.")
		case errors.Is(err, os.ErrDeadlineExceeded):
			x.error(408, "invalid_request_error", "request_timeout", "Timed out reading the request body.")
		default:
			x.fail(errBody)
		}
		return
	}
	conn.SetWriteDeadline(time.Now().Add(s.RequestTimeout + writeTimeout))

	req, err := parseRequest(data)
	x.requestedModel = req.RequestedModel
	if err != nil {
		x.fail(err)
		return
	}
	req.RequestID = x.id
	ctx, cancel := context.WithTimeout(r.Context(), s.RequestTimeout)
	defer cancel()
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
	if choice.Message.Role != domain.Assistant || len(choice.Message.ToolCalls) != 0 {
		x.fail(invalid)
		return
	}
	switch choice.FinishReason {
	case domain.Stop, domain.Length, domain.Filtered:
	default:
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
	if d := choice.Message.ProviderData; d != nil {
		if d.Provider == "" || !json.Valid(d.Data) {
			x.fail(invalid)
			return
		}
		message["provider_data"] = providerData{Provider: d.Provider, Data: d.Data}
	}
	result := map[string]any{
		"id":      "chatcmpl-" + x.id,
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
		usage := map[string]any{"prompt_tokens": u.Input, "completion_tokens": u.Output, "total_tokens": u.Total}
		if u.CacheRead > 0 {
			usage["prompt_tokens_details"] = map[string]int{"cached_tokens": u.CacheRead}
		}
		result["usage"] = usage
	}
	writeJSON(x, http.StatusOK, result)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}
