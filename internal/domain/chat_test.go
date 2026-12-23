package domain

import "testing"

func TestRequestValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Request)
		want   error
	}{
		{"valid", func(*Request) {}, nil},
		{"zero temperature", func(r *Request) { r.Temperature = new(float64) }, nil},
		{"missing model", func(r *Request) { r.RequestedModel = " " }, ErrModelRequired},
		{"no messages", func(r *Request) { r.Messages = nil }, ErrMessages},
		{"role", func(r *Request) { r.Messages[0].Role = "root" }, ErrMessages},
		{"blank", func(r *Request) { r.Messages[0].Content[0].Text = " " }, ErrMessages},
		{"image", func(r *Request) { r.Messages[0].Content[0].Type = "image" }, ErrUnsupported},
		{"tool without id", func(r *Request) { r.Messages[0].Role = Tool }, ErrMessages},
		{"user call", func(r *Request) { r.Messages[0].ToolCalls = []ToolCall{{ID: "a", Name: "tool"}} }, ErrMessages},
		{"assistant call", func(r *Request) {
			r.Messages[0] = Message{Role: Assistant, ToolCalls: []ToolCall{{ID: "a", Name: "tool"}}}
		}, nil},
		{"tool name", func(r *Request) { r.Tools = []ToolDefinition{{}} }, ErrTools},
		{"temperature", func(r *Request) { v := 2.1; r.Temperature = &v }, ErrTemperature},
		{"output", func(r *Request) { r.MaxTokens = new(int) }, ErrMaxTokens},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Request{RequestedModel: "a", Messages: []Message{{Role: User, Content: []ContentBlock{{Type: "text", Text: "hello"}}}}}
			tc.change(&r)
			if got := r.Validate(); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestUsage(t *testing.T) {
	for _, u := range []Usage{{Input: -1}, {Output: -1}, {Total: -1}} {
		if u.Validate() == nil {
			t.Errorf("accepted %+v", u)
		}
	}
	var u Usage
	if u.Source != UsageUnknown || u.Validate() != nil {
		t.Fatal("missing usage must remain unknown")
	}
}
