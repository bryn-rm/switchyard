package api

import (
	"context"
	"errors"
	"math"
	"strconv"

	"github.com/bryn-rm/switchyard/internal/domain"
)

func (x *exchange) error(status int, kind, code, message string) {
	x.code = code
	writeJSON(x, status, map[string]any{"error": map[string]any{
		"type": kind, "code": code, "message": message, "param": nil,
	}})
}

// fail never exposes an arbitrary error string or a request body.
func (x *exchange) fail(err error) {
	var pe *domain.ProviderError
	var re domain.RequestError
	switch {
	case errors.Is(err, domain.ErrModelNotFound):
		x.error(404, "invalid_request_error", "model_not_found", domain.ErrModelNotFound.Error())
	case errors.Is(err, domain.ErrUnsupported):
		x.error(400, "invalid_request_error", "unsupported_feature", domain.ErrUnsupported.Error())
	case errors.Is(err, domain.ErrContextLength):
		x.error(400, "invalid_request_error", "context_length_exceeded", domain.ErrContextLength.Error())
	case errors.As(err, &re):
		x.error(400, "invalid_request_error", "invalid_request", re.Error())
	case errors.Is(err, context.Canceled):
		x.error(408, "request_error", "request_cancelled", "Request cancelled.")
	case errors.Is(err, context.DeadlineExceeded):
		x.error(504, "server_error", "timeout", "Request timed out.")
	case errors.As(err, &pe):
		x.failProvider(pe)
	default:
		x.internal = err
		x.error(500, "server_error", "internal_error", "Internal gateway error.")
	}
}

func (x *exchange) failProvider(pe *domain.ProviderError) {
	if pe.RetryAfter > 0 {
		x.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(pe.RetryAfter.Seconds()))))
	}
	switch pe.Kind {
	case domain.RateLimited:
		x.error(429, "rate_limit_error", "rate_limit_exceeded", "Provider rate limit exceeded.")
	case domain.Timeout:
		x.error(504, "server_error", "timeout", "Provider timed out.")
	case domain.Unavailable:
		x.error(503, "server_error", "provider_unavailable", "Provider unavailable.")
	case domain.Rejected:
		x.error(400, "invalid_request_error", "provider_rejected_request", "The provider rejected this request.")
	default:
		// Rejected gateway credentials and exhausted accounts are the
		// operator's problem. The attempt log has the kind, so the client sees
		// only a generic failure.
		x.error(502, "server_error", "upstream_error", "Provider request failed.")
	}
}
