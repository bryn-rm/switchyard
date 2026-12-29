package api

import (
	"encoding/json"

	"github.com/bryn-rm/switchyard/internal/domain"
)

type chatTool struct {
	Type     string `json:"type"`
	Function *struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
		Strict      bool            `json:"strict"`
	} `json:"function"`
	// Custom tools take free text, which not every provider supports.
	Custom json.RawMessage `json:"custom"`
}

type chatToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function chatFunctionCall `json:"function"`
	// SDKs keep the index when they assemble a streamed message.
	Index  *int            `json:"index,omitempty"`
	Custom json.RawMessage `json:"custom,omitempty"`
}

type chatFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	// The SDK's stream helper adds the arguments it parsed. They repeat
	// Arguments, so they are ignored.
	Parsed json.RawMessage `json:"parsed_arguments,omitempty"`
}

func parseTools(wire chatRequest, req *domain.Request) error {
	for _, t := range wire.Tools {
		if t.Type != "function" || present(t.Custom) {
			return domain.ErrUnsupported
		}
		if t.Function == nil {
			return domain.ErrTools
		}
		tool := domain.ToolDefinition{Name: t.Function.Name, Description: t.Function.Description, Strict: t.Function.Strict}
		if present(t.Function.Parameters) {
			tool.Parameters = t.Function.Parameters
		}
		req.Tools = append(req.Tools, tool)
	}
	req.SerialTools = len(req.Tools) > 0 && wire.ParallelToolCalls != nil && !*wire.ParallelToolCalls
	if !present(wire.ToolChoice) {
		return nil
	}

	var mode string
	if json.Unmarshal(wire.ToolChoice, &mode) == nil {
		switch mode {
		case "auto":
		case "none":
			req.ToolChoice.Mode = domain.ToolsNone
		case "required":
			req.ToolChoice.Mode = domain.ToolsRequired
		default:
			return domain.ErrToolChoice
		}
		return nil
	}
	var kind struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(wire.ToolChoice, &kind) != nil || kind.Type == "" {
		return domain.ErrToolChoice
	}
	if kind.Type != "function" {
		return domain.ErrUnsupported // Such as a list of allowed tools.
	}
	var named struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if decode(wire.ToolChoice, &named) != nil {
		return domain.ErrToolChoice
	}
	req.ToolChoice = domain.ToolChoice{Mode: domain.ToolNamed, Name: named.Function.Name}
	return nil
}

func parseToolCalls(wire []chatToolCall) ([]domain.ToolCall, error) {
	var calls []domain.ToolCall
	for _, c := range wire {
		if c.Type != "function" || present(c.Custom) {
			return nil, domain.ErrUnsupported
		}
		calls = append(calls, domain.ToolCall{ID: c.ID, Name: c.Function.Name, Arguments: c.Function.Arguments})
	}
	return calls, nil
}
