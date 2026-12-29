package domain

import "time"

// RequestError is a rejection the client can correct. Its text is fixed and
// suitable for client responses.
type RequestError string

func (e RequestError) Error() string { return string(e) }

const (
	ErrModelRequired RequestError = "model is required"
	ErrModelNotFound RequestError = "model not found"
	ErrMessages      RequestError = "expected non-empty messages with valid roles and content"
	ErrTools         RequestError = "each tool requires a unique name of up to 64 letters, digits, underscores or dashes, and an object schema"
	ErrToolChoice    RequestError = "tool_choice must be auto, none, required or one of the request's tools"
	ErrToolHistory   RequestError = "each tool call requires a unique ID, a name and one tool message directly after it"
	ErrToolArguments RequestError = "tool call arguments must be a JSON object"
	ErrTemperature   RequestError = "temperature must be between 0 and 2"
	ErrNoTemperature RequestError = "this model does not support temperature"
	ErrSystemOrder   RequestError = "this model does not accept a system or developer message at that position"
	ErrMaxTokens     RequestError = "output token limit must be positive and within model limits"
	ErrContextLength RequestError = "request exceeds the model context window"
	ErrUnsupported   RequestError = "requested feature is not supported"
)

type ErrorKind string

const (
	RateLimited ErrorKind = "rate_limit"
	Unavailable ErrorKind = "unavailable"
	Timeout     ErrorKind = "timeout"
	// AuthFailed means the provider rejected the gateway's credentials.
	AuthFailed ErrorKind = "authentication"
	// Forbidden means the credentials are valid but may not use this model.
	Forbidden ErrorKind = "forbidden"
	// QuotaExhausted means the gateway's provider account is out of credit or
	// over a spending limit. Waiting does not help, unlike RateLimited.
	QuotaExhausted ErrorKind = "quota_exhausted"
	// Rejected means the provider considered the request itself invalid.
	Rejected ErrorKind = "rejected"
	// UpstreamFailure covers malformed results and unclassified failures.
	UpstreamFailure ErrorKind = "upstream_error"
)

// ProviderError carries no upstream message, which could contain request data.
type ProviderError struct {
	Kind       ErrorKind
	Retryable  bool
	RetryAfter time.Duration // Zero when the provider gave no delay.
	UpstreamID string
}

func (e *ProviderError) Error() string { return string(e.Kind) }
