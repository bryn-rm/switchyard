package domain

import (
	"errors"
	"io"
)

// Stream delivers one answer in order. Next returns io.EOF only after a Finish
// event. Any other error ends the stream without one. Calls must not overlap.
// Close stops upstream work and must follow every stream, finished or not.
type Stream interface {
	Next() (StreamEvent, error)
	Close() error
}

// StreamEvent is one step of an answer. Exactly one field is set.
type StreamEvent struct {
	Text     string
	ToolCall *ToolCallDelta
	Finish   *Finish
}

// ToolCallDelta starts a tool call, with the next free index, an ID and a
// name, or adds arguments to one that has started.
type ToolCallDelta struct {
	Index     int
	ID, Name  string
	Arguments string
}

// Finish is the outcome of a complete answer.
type Finish struct {
	Reason       FinishReason
	Usage        Usage
	ProviderData *ProviderData
}

var errStream = errors.New("stream events out of order")

// StreamCheck enforces the order of events that Stream promises.
type StreamCheck struct {
	calls    int
	finished bool
}

// Next checks one result of Stream.Next.
func (c *StreamCheck) Next(e StreamEvent, err error) error {
	switch {
	case err == io.EOF:
		if !c.finished {
			return errStream
		}
		return nil
	case err != nil:
		return nil
	case c.finished:
		return errStream
	}
	switch t := e.ToolCall; {
	case t != nil && (e.Text != "" || e.Finish != nil), t == nil && (e.Text != "") == (e.Finish != nil):
		return errStream
	case t != nil && t.Index == c.calls && t.ID != "" && t.Name != "":
		c.calls++
	case t != nil && (t.Index < 0 || t.Index >= c.calls || t.ID != "" || t.Name != "" || t.Arguments == ""):
		return errStream
	}
	if f := e.Finish; f != nil {
		c.finished = true
		if f.Reason == ToolCalls && c.calls == 0 || f.Reason == Stop && c.calls > 0 {
			return errStream
		}
		return f.Usage.Validate()
	}
	return nil
}
