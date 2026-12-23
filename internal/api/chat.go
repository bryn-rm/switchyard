package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
)

type Completer interface {
	Complete(context.Context, domain.Request) (*domain.Response, error)
}

const maxBodyBytes = 1 << 20

type chatRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role       domain.Role     `json:"role"`
		Content    json.RawMessage `json:"content"`
		ToolCalls  json.RawMessage `json:"tool_calls"`
		ToolCallID *string         `json:"tool_call_id"`
	} `json:"messages"`
	Temperature         *float64        `json:"temperature"`
	MaxTokens           *int            `json:"max_tokens"`
	MaxCompletionTokens *int            `json:"max_completion_tokens"`
	Stream              bool            `json:"stream"`
	Tools               json.RawMessage `json:"tools"`
	N                   *int            `json:"n"`
}

var errBadJSON = errors.New("invalid JSON or unsupported request field")
var errConflictingLimits = errors.New("specify only one of max_tokens and max_completion_tokens")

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
	if wire.MaxTokens != nil && wire.MaxCompletionTokens != nil {
		return req, errConflictingLimits
	}
	if wire.MaxCompletionTokens != nil {
		wire.MaxTokens = wire.MaxCompletionTokens
	}
	if wire.Stream || wire.Tools != nil || (wire.N != nil && *wire.N != 1) {
		return req, domain.ErrUnsupported
	}
	req = domain.Request{RequestedModel: wire.Model, Temperature: wire.Temperature, MaxTokens: wire.MaxTokens}
	for _, m := range wire.Messages {
		if m.Role == domain.Tool || m.ToolCalls != nil || m.ToolCallID != nil {
			return req, domain.ErrUnsupported
		}
		msg := domain.Message{Role: m.Role}
		if len(m.Content) > 0 && m.Content[0] == '[' {
			var blocks []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if err := decode(m.Content, &blocks); err != nil {
				return req, domain.ErrMessages
			}
			for _, b := range blocks {
				msg.Content = append(msg.Content, domain.ContentBlock{Type: b.Type, Text: b.Text})
			}
		} else {
			var text string
			if json.Unmarshal(m.Content, &text) != nil {
				return req, domain.ErrMessages
			}
			msg.Content = []domain.ContentBlock{{Type: "text", Text: text}}
		}
		req.Messages = append(req.Messages, msg)
	}
	return req, nil
}

func chatHandler(service Completer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := rand.Text()
		w.Header().Set("X-Request-ID", id)
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			writeError(w, 405, "invalid_request_error", "method_not_allowed", "Use POST for chat completions.")
			return
		}
		if ct := r.Header.Get("Content-Type"); ct != "" {
			if media, _, _ := mime.ParseMediaType(ct); media != "application/json" {
				writeError(w, 415, "invalid_request_error", "unsupported_media_type", "Expected application/json.")
				return
			}
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
		if err != nil {
			var large *http.MaxBytesError
			if errors.As(err, &large) {
				writeError(w, 413, "invalid_request_error", "request_too_large", "Request exceeds 1 MiB.")
			} else {
				writeFailure(w, errBadJSON)
			}
			return
		}
		req, err := parseRequest(data)
		if err != nil {
			writeFailure(w, err)
			return
		}
		req.RequestID = id
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		resp, err := service.Complete(ctx, req)
		if err != nil {
			writeFailure(w, err)
			return
		}
		writeCompletion(w, id, resp)
	}
}

func writeCompletion(w http.ResponseWriter, id string, resp *domain.Response) {
	// Reject malformed results before committing an HTTP success response.
	invalid := &domain.ProviderError{Kind: domain.UpstreamFailure}
	if resp == nil || resp.Model == "" || len(resp.Choices) != 1 || resp.Usage.Validate() != nil {
		writeFailure(w, invalid)
		return
	}
	choice := resp.Choices[0]
	if choice.Message.Role != domain.Assistant || len(choice.Message.ToolCalls) != 0 {
		writeFailure(w, invalid)
		return
	}
	switch choice.FinishReason {
	case domain.Stop, domain.Length, domain.Filtered:
	default:
		writeFailure(w, invalid)
		return
	}
	var content strings.Builder
	for _, b := range choice.Message.Content {
		if b.Type != "text" {
			writeFailure(w, invalid)
			return
		}
		content.WriteString(b.Text)
	}
	result := map[string]any{
		"id":      "chatcmpl-" + id,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   resp.Model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]any{"role": choice.Message.Role, "content": content.String()},
			"finish_reason": choice.FinishReason,
		}},
	}
	if u := resp.Usage; u.Source != domain.UsageUnknown {
		result["usage"] = map[string]int{"prompt_tokens": u.Input, "completion_tokens": u.Output, "total_tokens": u.Total}
	}
	writeJSON(w, http.StatusOK, result)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}
