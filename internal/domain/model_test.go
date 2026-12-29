package domain

import (
	"testing"
	"time"
)

func TestModelValidation(t *testing.T) {
	rates := Rates{Input: 4, CacheRead: 1, CacheWrite: 5, Output: 20}
	for name, tc := range map[string]struct {
		change func(*Model)
		valid  bool
	}{
		"valid":              {func(*Model) {}, true},
		"local":              {func(m *Model) { m.Deployment, m.DataPolicy, m.Prices = Local, LocalOnly, Free }, true},
		"own server":         {func(m *Model) { m.DataPolicy, m.Prices = OperatorHosted, Free }, true},
		"long input":         {func(m *Model) { m.Prices[0].LongInput, m.Prices[0].LongRates = 9, rates }, true},
		"later price":        {func(m *Model) { m.Prices = append(m.Prices, Price{"v2", time.Unix(1, 0), rates, 0, Rates{}}) }, true},
		"wrong ID":           {func(m *Model) { m.ID = "b" }, false},
		"no text":            {func(m *Model) { m.Capabilities.Text = false }, false},
		"output over window": {func(m *Model) { m.Capabilities.MaxOutputTokens = 101 }, false},
		"no deployment":      {func(m *Model) { m.Deployment = "" }, false},
		"no policy":          {func(m *Model) { m.DataPolicy = "" }, false},
		"remote but private": {func(m *Model) { m.DataPolicy = LocalOnly }, false},
		"no price":           {func(m *Model) { m.Prices = nil }, false},
		"free third party":   {func(m *Model) { m.Prices = Free }, false},
		"unversioned":        {func(m *Model) { m.Prices[0].Version = "" }, false},
		"negative":           {func(m *Model) { m.Prices[0].Rates.Output = -1 }, false},
		"no threshold":       {func(m *Model) { m.Prices[0].LongRates = rates }, false},
		"no long rates":      {func(m *Model) { m.Prices[0].LongInput = 9 }, false},
		"unordered":          {func(m *Model) { m.Prices = append(m.Prices, m.Prices[0]) }, false},
	} {
		m := Model{ID: "p/m", Provider: "p", Upstream: "m", Deployment: Remote, DataPolicy: ThirdParty,
			Capabilities: Capabilities{ContextWindow: 100, MaxOutputTokens: 10, Text: true},
			Prices:       []Price{{Version: "v1", Rates: rates}}}
		tc.change(&m)
		if err := m.Validate(); (err == nil) != tc.valid {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCapabilities(t *testing.T) {
	full := Capabilities{ContextWindow: 100, MaxOutputTokens: 10, Text: true, ImageInput: true, Streaming: true, Tools: true, StructuredOutput: true, Temperature: true,
		ForcedTools: true, StrictTools: true, SerialTools: true}
	if got := full.Only(full); got != full {
		t.Errorf("dropped a shared feature: %+v", got)
	}
	text := full.Only(Capabilities{Text: true})
	if text != (Capabilities{ContextWindow: 100, MaxOutputTokens: 10, Text: true}) {
		t.Errorf("kept an unshared feature: %+v", text)
	}

	plainTools := full
	plainTools.ForcedTools, plainTools.StrictTools, plainTools.SerialTools = false, false, false
	for name, r := range map[string]Request{
		"required": {ToolChoice: ToolChoice{Mode: ToolsRequired}},
		"named":    {ToolChoice: ToolChoice{ToolNamed, "f"}},
		"strict":   {Tools: []ToolDefinition{{Name: "f", Strict: true}}},
		"serial":   {SerialTools: true},
	} {
		if plainTools.Check(r) != ErrUnsupported || full.Check(r) != nil {
			t.Errorf("%s: %v, %v", name, plainTools.Check(r), full.Check(r))
		}
	}
	if err := plainTools.Check(Request{Tools: []ToolDefinition{{Name: "f"}}, ToolChoice: ToolChoice{Mode: ToolsNone}}); err != nil {
		t.Errorf("optional tools: %v", err)
	}

	limit := func(n int) *int { return &n }
	call := Message{Role: Assistant, ToolCalls: []ToolCall{{ID: "a", Name: "f"}}}
	for name, tc := range map[string]struct {
		request Request
		want    error
	}{
		"plain":        {Request{}, nil},
		"at limit":     {Request{MaxTokens: limit(10)}, nil},
		"over limit":   {Request{MaxTokens: limit(11)}, ErrMaxTokens},
		"temperature":  {Request{Temperature: new(float64)}, ErrNoTemperature},
		"stream":       {Request{Stream: true}, ErrUnsupported},
		"tools":        {Request{Tools: []ToolDefinition{{Name: "f"}}}, ErrUnsupported},
		"tool history": {Request{Messages: []Message{call}}, ErrUnsupported},
	} {
		if got := text.Check(tc.request); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
		if tc.want != nil && tc.want != ErrMaxTokens && full.Check(tc.request) != nil {
			t.Errorf("%s: rejected although supported", name)
		}
	}
}
