package domain

import "errors"

// Only these fixed descriptions are suitable for client responses.
var (
	ErrModelRequired = errors.New("model is required")
	ErrModelNotFound = errors.New("model not found")
	ErrMessages      = errors.New("expected non-empty messages with valid roles and content")
	ErrTools         = errors.New("each tool requires a name")
	ErrTemperature   = errors.New("temperature must be between 0 and 2")
	ErrMaxTokens     = errors.New("output token limit must be positive and within model limits")
	ErrContextLength = errors.New("request exceeds the model context window")
	ErrUnsupported   = errors.New("requested feature is not supported")
)

type ErrorKind string

const (
	RateLimited     ErrorKind = "rate_limit"
	Unavailable     ErrorKind = "unavailable"
	Timeout         ErrorKind = "timeout"
	UpstreamFailure ErrorKind = "upstream_error"
)

type ProviderError struct {
	Kind       ErrorKind
	Retryable  bool
	UpstreamID string
}

func (e *ProviderError) Error() string { return string(e.Kind) }
