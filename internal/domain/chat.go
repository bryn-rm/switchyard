// Package domain defines the provider-independent inference contract.
package domain

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
)

type Request struct {
	RequestID, AttemptID string
	RequestedModel       string
	Model                Model // Filled by the registry without rewriting RequestedModel.
	Messages             []Message
	Temperature          *float64
	MaxTokens            *int
	Stream               bool
	Tools                []ToolDefinition
	ToolChoice           ToolChoice
	// SerialTools limits the answer to one tool call at a time.
	SerialTools bool

	// Caller is nil without projects.
	Caller *Caller
	// OnAttempt, if set, receives every attempt as it ends. It is called before
	// the attempt's result is returned, and never for two at once.
	OnAttempt func(Attempt)
}

type Role string

const (
	System    Role = "system"
	Developer Role = "developer"
	User      Role = "user"
	Assistant Role = "assistant"
	Tool      Role = "tool"
)

type Message struct {
	Role       Role
	Content    []ContentBlock
	ToolCalls  []ToolCall
	ToolCallID string
	// ProviderData is set only on assistant messages.
	ProviderData *ProviderData
}

// ProviderData is opaque state, such as signed reasoning, that one provider
// needs back unchanged on later turns. It holds the provider's own form of the
// whole assistant message, so block order survives. Never log or interpret it
// outside that provider's adapter.
type ProviderData struct {
	Provider string
	Data     json.RawMessage
}

type ContentBlock struct {
	Type string
	Text string
}

func (r Request) Validate() error {
	if strings.TrimSpace(r.RequestedModel) == "" {
		return ErrModelRequired
	}
	if len(r.Messages) == 0 {
		return ErrMessages
	}
	for _, m := range r.Messages {
		switch m.Role {
		case User, System, Developer, Assistant, Tool:
		default:
			return ErrMessages
		}
		if (m.Role == Tool) != (m.ToolCallID != "") || (len(m.ToolCalls) > 0 && m.Role != Assistant) {
			return ErrMessages
		}
		if len(m.Content) == 0 && len(m.ToolCalls) == 0 {
			return ErrMessages
		}
		if d := m.ProviderData; d != nil && (m.Role != Assistant || d.Provider == "" || !json.Valid(d.Data)) {
			return ErrMessages
		}
		// Models can return empty text and tools can return nothing, so only
		// instructions and user turns need visible text.
		blank := m.Role != Assistant && m.Role != Tool
		for _, block := range m.Content {
			if block.Type != "text" {
				return ErrUnsupported
			}
			if strings.TrimSpace(block.Text) != "" {
				blank = false
			}
		}
		if blank {
			return ErrMessages
		}
	}
	if err := validateTools(r); err != nil {
		return err
	}
	if t := r.Temperature; t != nil && (*t < 0 || *t > 2 || math.IsNaN(*t)) {
		return ErrTemperature
	}
	if r.MaxTokens != nil && *r.MaxTokens < 1 {
		return ErrMaxTokens
	}
	return nil
}

// Check rejects incompatible requests before the provider is called.
func (c Capabilities) Check(r Request) error {
	if !c.Text || (r.Stream && !c.Streaming) || (len(r.Tools) > 0 && !c.Tools) {
		return ErrUnsupported
	}
	if r.ToolChoice.forced() && !c.ForcedTools || r.SerialTools && !c.SerialTools {
		return ErrUnsupported
	}
	for _, tool := range r.Tools {
		if tool.Strict && !c.StrictTools {
			return ErrUnsupported
		}
	}
	if r.Temperature != nil && !c.Temperature {
		return ErrNoTemperature
	}
	for _, m := range r.Messages {
		if !c.Tools && (m.Role == Tool || len(m.ToolCalls) > 0) {
			return ErrUnsupported
		}
	}
	if r.MaxTokens != nil && *r.MaxTokens > c.MaxOutputTokens {
		return ErrMaxTokens
	}
	return nil
}

type Response struct {
	Model   string
	Choices []Choice
	Usage   Usage
}

type Choice struct {
	Message      Message
	FinishReason FinishReason
}

type FinishReason string

const (
	Stop      FinishReason = "stop"
	Length    FinishReason = "length"
	ToolCalls FinishReason = "tool_calls"
	Filtered  FinishReason = "content_filter"
	Unknown   FinishReason = "unknown"
)

type UsageSource string

const (
	UsageUnknown UsageSource = ""
	Reported     UsageSource = "reported"
	Estimated    UsageSource = "estimated"
)

// Usage counts tokens. Input includes the cached portions, which are priced
// separately: CacheRead was served from a provider cache, CacheWrite stored.
type Usage struct {
	Input, Output, Total  int
	CacheRead, CacheWrite int
	Source                UsageSource
}

func (u Usage) Validate() error {
	if u.Input < 0 || u.Output < 0 || u.Total < 0 || u.CacheRead < 0 || u.CacheWrite < 0 {
		return errors.New("negative token count")
	}
	if u.CacheRead+u.CacheWrite > u.Input {
		return errors.New("cached tokens exceed input tokens")
	}
	return nil
}
