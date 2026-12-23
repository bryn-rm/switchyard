// Package domain defines the provider-independent inference contract.
package domain

import (
	"errors"
	"math"
	"strings"
)

type Model struct {
	ID, Provider, Upstream string
	Capabilities           Capabilities
	Local                  bool
}

type Capabilities struct {
	ContextWindow, MaxOutputTokens           int
	Text, Streaming, Tools, StructuredOutput bool
}

type Request struct {
	RequestID, AttemptID string
	RequestedModel       string
	Model                Model // Filled by the registry without rewriting RequestedModel.
	Messages             []Message
	Temperature          *float64
	MaxTokens            *int
	Stream               bool
	Tools                []ToolDefinition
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
}

type ContentBlock struct {
	Type string
	Text string
}

type ToolDefinition struct {
	Name, Description string
	Parameters        map[string]any
}

type ToolCall struct {
	ID, Name, Arguments string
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
		for _, block := range m.Content {
			if block.Type != "text" {
				return ErrUnsupported
			}
			if strings.TrimSpace(block.Text) == "" {
				return ErrMessages
			}
		}
		for _, call := range m.ToolCalls {
			if call.ID == "" || strings.TrimSpace(call.Name) == "" {
				return ErrMessages
			}
		}
	}
	for _, tool := range r.Tools {
		if strings.TrimSpace(tool.Name) == "" {
			return ErrTools
		}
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

type Usage struct {
	Input, Output, Total int
	Source               UsageSource
}

func (u Usage) Validate() error {
	if u.Input < 0 || u.Output < 0 || u.Total < 0 {
		return errors.New("negative token count")
	}
	return nil
}

type StreamEvent struct {
	ChoiceIndex  int
	Delta        string
	ToolDelta    *ToolCall
	Usage        *Usage
	FinishReason FinishReason
	Err          error
}
