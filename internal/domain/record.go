package domain

import (
	"context"
	"errors"
	"time"
)

// Attempt is the record of one provider call.
type Attempt struct {
	ID, Provider, Model string
	Number              int // From 1 within its request.
	Outcome             string
	Started, Finished   time.Time
	Usage               Usage
	// Streamed counts the bytes of output received before a stream ended. It
	// shows that a provider did work even if it never reported any usage.
	Streamed int
}

// Outcomes other than the kinds of provider errors.
const (
	OutcomeCompleted    = "completed"
	OutcomeCancelled    = "cancelled"
	OutcomeDeadline     = "deadline"
	OutcomeRequest      = "request" // The request was at fault.
	OutcomeUnclassified = "unclassified"
)

// Outcome names the result of an attempt or a request for logs and records.
func Outcome(err error) string {
	var pe *ProviderError
	var re RequestError
	switch {
	case err == nil:
		return OutcomeCompleted
	case errors.As(err, &pe):
		return string(pe.Kind)
	case errors.As(err, &re):
		return OutcomeRequest
	case errors.Is(err, context.Canceled):
		return OutcomeCancelled
	case errors.Is(err, context.DeadlineExceeded):
		return OutcomeDeadline
	}
	return OutcomeUnclassified
}

// RequestRecord is what remains of a finished request. It has no content.
type RequestRecord struct {
	ID, ProjectID, KeyID string
	RequestedModel       string
	Stream               bool
	Outcome              string
	Started, Finished    time.Time
	Attempts             []Attempt
}
