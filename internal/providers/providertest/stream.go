package providertest

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
)

// Tool is the function that a CallsTools fixture calls.
const Tool = "get_weather"

// ToolRequest offers Tool to one of the provider's models.
func ToolRequest(t *testing.T, p providers.Provider, model string) domain.Request {
	t.Helper()
	r := Request(t, p, model)
	r.Tools = []domain.ToolDefinition{
		{Name: Tool, Description: "Current weather", Parameters: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`)},
		{Name: "get_time"},
	}
	return r
}

// Collect reads a stream to its end, checks the order of its events, and
// returns the assembled message. It closes the stream.
func Collect(t *testing.T, s domain.Stream) (domain.Message, *domain.Finish, error) {
	t.Helper()
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	}()
	message := domain.Message{Role: domain.Assistant}
	var finish *domain.Finish
	var check domain.StreamCheck
	text := ""
	for {
		e, err := s.Next()
		if broken := check.Next(e, err); broken != nil {
			t.Fatalf("event %+v, %v: %v", e, err, broken)
		}
		if err != nil {
			if text != "" {
				message.Content = []domain.ContentBlock{{Type: "text", Text: text}}
			}
			if err == io.EOF {
				message.ProviderData = finish.ProviderData
				err = nil
			}
			return message, finish, err
		}
		text += e.Text
		if c := e.ToolCall; c != nil {
			if c.Index == len(message.ToolCalls) {
				message.ToolCalls = append(message.ToolCalls, domain.ToolCall{ID: c.ID, Name: c.Name})
			}
			message.ToolCalls[c.Index].Arguments += c.Arguments
		}
		if e.Finish != nil {
			finish = e.Finish
		}
	}
}

func checkToolCalls(t *testing.T, m domain.Message, finish domain.FinishReason) {
	t.Helper()
	if finish != domain.ToolCalls || len(m.ToolCalls) != 2 || m.ToolCalls[0].ID == m.ToolCalls[1].ID {
		t.Fatalf("finish reason %q, calls %+v", finish, m.ToolCalls)
	}
	for _, c := range m.ToolCalls {
		var args map[string]any
		if c.ID == "" || c.Name == "" || json.Unmarshal([]byte(c.Arguments), &args) != nil || len(args) == 0 {
			t.Errorf("call %+v", c)
		}
	}
}

// answerTools continues the conversation with a result for each call.
func answerTools(r *domain.Request, m domain.Message) {
	r.Messages = append(r.Messages, m)
	for _, c := range m.ToolCalls {
		r.Messages = append(r.Messages, domain.Message{Role: domain.Tool, ToolCallID: c.ID, Content: []domain.ContentBlock{{Type: "text", Text: "sunny"}}})
	}
}

// RunStream checks the streaming provider contract.
func RunStream(t *testing.T, fixture Fixture) {
	for scenario, want := range answers {
		t.Run(string(scenario), func(t *testing.T) { testStream(t, fixture, scenario, want) })
	}
	t.Run(string(CallsTools), func(t *testing.T) { testStreamedCalls(t, fixture) })
	for scenario, want := range failures {
		t.Run(string(scenario), func(t *testing.T) { testBrokenStream(t, fixture, scenario, want) })
	}
	t.Run(string(CutShort), func(t *testing.T) {
		testBrokenStream(t, fixture, CutShort, domain.ProviderError{Kind: domain.Unavailable, Retryable: true})
	})
	testStreamEnds(t, fixture)
}

func testStream(t *testing.T, fixture Fixture, scenario Scenario, want domain.FinishReason) {
	p, model := fixture(t, scenario)
	r := Request(t, p, model)
	if scenario == Truncated {
		one := 1
		r.MaxTokens = &one
	}
	s, err := p.Stream(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	m, finish, err := Collect(t, s)
	if err != nil {
		t.Fatal(err)
	}
	if finish.Reason != want || finish.Usage.Source == domain.UsageUnknown || scenario == Success && len(m.Content) == 0 {
		t.Errorf("message %+v, finish %+v", m, finish)
	}
	if d := finish.ProviderData; d != nil && (d.Provider != p.ID() || !json.Valid(d.Data)) {
		t.Errorf("provider data: %+v", d)
	}
	if _, err := s.Next(); err != io.EOF {
		t.Errorf("after the end: %v", err)
	}
}

func testStreamedCalls(t *testing.T, fixture Fixture) {
	p, model := fixture(t, CallsTools)
	r := ToolRequest(t, p, model)
	for _, step := range []string{"calling", "returning the results"} {
		s, err := p.Stream(t.Context(), r)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		m, finish, err := Collect(t, s)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if step == "calling" {
			checkToolCalls(t, m, finish.Reason)
			answerTools(&r, m)
		}
	}
}

func testBrokenStream(t *testing.T, fixture Fixture, scenario Scenario, want domain.ProviderError) {
	p, model := fixture(t, scenario)
	s, err := p.Stream(t.Context(), Request(t, p, model))
	if err == nil {
		var finish *domain.Finish
		if _, finish, err = Collect(t, s); finish != nil {
			t.Errorf("finished as well: %+v", finish)
		}
	}
	checkFailure(t, err, want)
}

// testStreamEnds stops reading early. The fixture server waits for open
// requests, so this also shows that the adapter stops the upstream work.
func testStreamEnds(t *testing.T, fixture Fixture) {
	for name, want := range map[string]error{"cancelled between events": context.Canceled, "deadline between events": context.DeadlineExceeded, "closed early": nil} {
		t.Run(name, func(t *testing.T) {
			p, model := fixture(t, Hang)
			ctx, cancel := context.WithCancel(t.Context())
			if want == context.DeadlineExceeded {
				ctx, cancel = context.WithTimeout(t.Context(), 100*time.Millisecond)
			}
			defer cancel()
			s, err := p.Stream(ctx, Request(t, p, model))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if e, err := s.Next(); err != nil || e.Text == "" {
				t.Fatalf("first event %+v, %v", e, err)
			}
			if want == nil {
				return
			}
			if want == context.Canceled {
				time.AfterFunc(20*time.Millisecond, cancel)
			}
			checkStops(t, want, func() error { _, err := s.Next(); return err })
		})
	}
}
