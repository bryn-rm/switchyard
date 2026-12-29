package domain

import (
	"bytes"
	"encoding/json"
	"strings"
)

type ToolDefinition struct {
	Name, Description string
	// Parameters is a JSON Schema object, kept as the client wrote it because
	// property order can influence a model. Empty means no parameters.
	Parameters json.RawMessage
	Strict     bool
}

// Schema returns the parameters, or an empty object schema without any.
func (t ToolDefinition) Schema() json.RawMessage {
	switch {
	case len(t.Parameters) > 0:
		return t.Parameters
	case t.Strict:
		// Providers reject a strict schema that leaves this open.
		return json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
	}
	return json.RawMessage(`{"type":"object","properties":{}}`)
}

// ToolCall is a request by the model. Arguments are the model's own text and
// may be invalid JSON, above all when the answer was cut short.
type ToolCall struct {
	ID, Name, Arguments string
}

type ToolMode string

const (
	ToolsAuto     ToolMode = "" // The model decides.
	ToolsNone     ToolMode = "none"
	ToolsRequired ToolMode = "required"
	ToolNamed     ToolMode = "named"
)

type ToolChoice struct {
	Mode ToolMode
	Name string // Set only with ToolNamed.
}

func (c ToolChoice) forced() bool { return c.Mode == ToolsRequired || c.Mode == ToolNamed }

func validateTools(r Request) error {
	names := map[string]bool{}
	for _, t := range r.Tools {
		schema := bytes.TrimSpace(t.Parameters)
		if !validToolName(t.Name) || names[t.Name] || len(schema) > 0 && (schema[0] != '{' || !json.Valid(schema)) {
			return ErrTools
		}
		names[t.Name] = true
	}
	switch c := r.ToolChoice; {
	case c.Mode == ToolNamed && !names[c.Name], c.Mode != ToolNamed && c.Name != "",
		c.Mode == ToolsRequired && len(r.Tools) == 0:
		return ErrToolChoice
	}

	// Providers refuse a call without a result, or a result without its call.
	waiting := map[string]bool{}
	for _, m := range r.Messages {
		if m.Role == Tool {
			if !waiting[m.ToolCallID] {
				return ErrToolHistory
			}
			delete(waiting, m.ToolCallID)
			continue
		}
		if len(waiting) > 0 {
			return ErrToolHistory
		}
		for _, call := range m.ToolCalls {
			if call.ID == "" || !validToolName(call.Name) || waiting[call.ID] {
				return ErrToolHistory
			}
			waiting[call.ID] = true
		}
	}
	if len(waiting) > 0 {
		return ErrToolHistory
	}
	return nil
}

// validToolName accepts the names that every provider accepts.
func validToolName(name string) bool {
	return name != "" && len(name) <= 64 && !strings.ContainsFunc(name, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')
	})
}
