package domain

import (
	"errors"
	"io"
	"testing"
)

func TestStreamCheck(t *testing.T) {
	text := StreamEvent{Text: "a"}
	call := func(index int, id, name, args string) StreamEvent {
		return StreamEvent{ToolCall: &ToolCallDelta{index, id, name, args}}
	}
	finish := func(r FinishReason) StreamEvent { return StreamEvent{Finish: &Finish{Reason: r}} }
	for name, tc := range map[string]struct {
		events []StreamEvent
		end    error
		valid  bool
	}{
		"text":                 {[]StreamEvent{text, text, finish(Stop)}, io.EOF, true},
		"no text":              {[]StreamEvent{finish(Length)}, io.EOF, true},
		"failure":              {[]StreamEvent{text}, errors.New("broken"), true},
		"calls":                {[]StreamEvent{text, call(0, "a", "f", ""), call(0, "", "", "{"), call(1, "b", "f", "{}"), call(0, "", "", "}"), finish(ToolCalls)}, io.EOF, true},
		"truncated call":       {[]StreamEvent{call(0, "a", "f", "{"), finish(Length)}, io.EOF, true},
		"no outcome":           {[]StreamEvent{text}, io.EOF, false},
		"empty event":          {[]StreamEvent{{}}, nil, false},
		"two fields":           {[]StreamEvent{{Text: "a", Finish: &Finish{Reason: Stop}}}, nil, false},
		"text beside a call":   {[]StreamEvent{{Text: "a", ToolCall: &ToolCallDelta{0, "a", "f", ""}}}, nil, false},
		"after the outcome":    {[]StreamEvent{finish(Stop), text}, nil, false},
		"skipped index":        {[]StreamEvent{call(1, "a", "f", "")}, nil, false},
		"negative index":       {[]StreamEvent{call(-1, "", "", "{")}, nil, false},
		"unnamed call":         {[]StreamEvent{call(0, "a", "", "")}, nil, false},
		"arguments first":      {[]StreamEvent{call(0, "", "", "{")}, nil, false},
		"started twice":        {[]StreamEvent{call(0, "a", "f", ""), call(0, "a", "f", "")}, nil, false},
		"stop after calls":     {[]StreamEvent{call(0, "a", "f", "{}"), finish(Stop)}, nil, false},
		"calls without a call": {[]StreamEvent{finish(ToolCalls)}, nil, false},
		"negative usage":       {[]StreamEvent{{Finish: &Finish{Reason: Stop, Usage: Usage{Input: -1}}}}, nil, false},
	} {
		var c StreamCheck
		var err error
		for _, e := range tc.events {
			if err == nil {
				err = c.Next(e, nil)
			}
		}
		if err == nil && tc.end != nil {
			err = c.Next(StreamEvent{}, tc.end)
		}
		if (err == nil) != tc.valid {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestToolValidation(t *testing.T) {
	user := Message{Role: User, Content: []ContentBlock{{Type: "text", Text: "hi"}}}
	calls := func(ids ...string) Message {
		m := Message{Role: Assistant}
		for _, id := range ids {
			m.ToolCalls = append(m.ToolCalls, ToolCall{ID: id, Name: "f"})
		}
		return m
	}
	result := func(id string) Message {
		return Message{Role: Tool, ToolCallID: id, Content: []ContentBlock{{Type: "text"}}}
	}
	f := []ToolDefinition{{Name: "f", Parameters: []byte(` {"type":"object"}`)}, {Name: "g-1_A"}}
	for name, tc := range map[string]struct {
		r    Request
		want error
	}{
		"tools":            {Request{Tools: f}, nil},
		"named":            {Request{Tools: f, ToolChoice: ToolChoice{ToolNamed, "f"}}, nil},
		"none without any": {Request{ToolChoice: ToolChoice{Mode: ToolsNone}}, nil},
		"unknown name":     {Request{Tools: f, ToolChoice: ToolChoice{ToolNamed, "h"}}, ErrToolChoice},
		"stray name":       {Request{Tools: f, ToolChoice: ToolChoice{ToolsRequired, "f"}}, ErrToolChoice},
		"nothing required": {Request{ToolChoice: ToolChoice{Mode: ToolsRequired}}, ErrToolChoice},
		"duplicate":        {Request{Tools: []ToolDefinition{{Name: "f"}, {Name: "f"}}}, ErrTools},
		"bad name":         {Request{Tools: []ToolDefinition{{Name: "a b"}}}, ErrTools},
		"long name":        {Request{Tools: []ToolDefinition{{Name: string(make([]byte, 65))}}}, ErrTools},
		"schema type":      {Request{Tools: []ToolDefinition{{Name: "f", Parameters: []byte(`[]`)}}}, ErrTools},
		"broken schema":    {Request{Tools: []ToolDefinition{{Name: "f", Parameters: []byte(`{`)}}}, ErrTools},

		"answered":           {Request{Messages: []Message{user, calls("a", "b"), result("b"), result("a"), user}}, nil},
		"IDs can repeat":     {Request{Messages: []Message{user, calls("a"), result("a"), calls("a"), result("a")}}, nil},
		"unanswered":         {Request{Messages: []Message{user, calls("a", "b"), result("a")}}, ErrToolHistory},
		"interrupted":        {Request{Messages: []Message{user, calls("a"), user, result("a")}}, ErrToolHistory},
		"answered twice":     {Request{Messages: []Message{user, calls("a"), result("a"), result("a")}}, ErrToolHistory},
		"result without any": {Request{Messages: []Message{user, result("a")}}, ErrToolHistory},
		"same ID":            {Request{Messages: []Message{user, calls("a", "a"), result("a")}}, ErrToolHistory},
		"no ID":              {Request{Messages: []Message{user, calls("")}}, ErrToolHistory},
	} {
		tc.r.RequestedModel = "m"
		if tc.r.Messages == nil {
			tc.r.Messages = []Message{user}
		}
		if got := tc.r.Validate(); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}
