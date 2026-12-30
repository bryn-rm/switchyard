package api

import (
	"context"
	"errors"
	"math"
	"strconv"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
)

func (x *exchange) error(status int, kind, code, message string) {
	x.reject(failure{status, kind, code, message})
}

func (x *exchange) reject(f failure) {
	x.code = f.code
	writeJSON(x, f.status, f.body())
}

// failure is the public form of an error.
type failure struct {
	status              int
	kind, code, message string
}

func (f failure) body() map[string]any {
	return map[string]any{"error": map[string]any{
		"type": f.kind, "code": f.code, "message": f.message, "param": nil,
	}}
}

// fail never exposes an arbitrary error string or a request body.
func (x *exchange) fail(err error) {
	var pe *domain.ProviderError
	var le *domain.LimitError
	var delay time.Duration
	if errors.As(err, &pe) {
		delay = pe.RetryAfter
	} else if errors.As(err, &le) {
		delay = le.RetryAfter
	}
	if delay > 0 {
		x.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(delay.Seconds()))))
	}
	if errors.Is(err, domain.ErrInvalidKey) {
		x.Header().Set("WWW-Authenticate", "Bearer")
	}
	x.reject(x.describe(err))
}

func (x *exchange) describe(err error) failure {
	var pe *domain.ProviderError
	var re domain.RequestError
	var le *domain.LimitError
	switch {
	case errors.Is(err, domain.ErrInvalidKey):
		return failure{401, "authentication_error", "invalid_api_key", "Missing or incorrect API key."}
	case errors.As(err, &le):
		return failure{429, "rate_limit_error", "project_limit_exceeded", limitMessage(le.Limit)}
	case errors.Is(err, domain.ErrNotFound):
		return failure{404, "invalid_request_error", "not_found", "The resource, or the parent it names, does not exist."}
	case errors.Is(err, domain.ErrConflict):
		return failure{409, "invalid_request_error", "already_exists", "This name is already in use there."}
	case errors.Is(err, domain.ErrStateUnavailable):
		x.internal = err
		return failure{503, "server_error", "gateway_unavailable", "The gateway cannot check access or limits at the moment."}
	case errors.Is(err, domain.ErrModelNotFound):
		return failure{404, "invalid_request_error", "model_not_found", domain.ErrModelNotFound.Error()}
	case errors.Is(err, domain.ErrUnsupported):
		return failure{400, "invalid_request_error", "unsupported_feature", domain.ErrUnsupported.Error()}
	case errors.Is(err, domain.ErrContextLength):
		return failure{400, "invalid_request_error", "context_length_exceeded", domain.ErrContextLength.Error()}
	case errors.As(err, &re):
		return failure{400, "invalid_request_error", "invalid_request", re.Error()}
	case errors.Is(err, context.Canceled):
		return failure{408, "request_error", "request_cancelled", "Request cancelled."}
	case errors.Is(err, context.DeadlineExceeded):
		return failure{504, "server_error", "timeout", "Request timed out."}
	case errors.As(err, &pe):
		return describeProvider(pe)
	}
	x.internal = err
	return failure{500, "server_error", "internal_error", "Internal gateway error."}
}

func limitMessage(limit string) string {
	switch limit {
	case "requests":
		return "The project has used its requests per minute."
	case "tokens":
		return "The project has used its tokens per minute."
	}
	return "The project has too many requests running."
}

func describeProvider(pe *domain.ProviderError) failure {
	switch pe.Kind {
	case domain.RateLimited:
		return failure{429, "rate_limit_error", "rate_limit_exceeded", "Provider rate limit exceeded."}
	case domain.Timeout:
		return failure{504, "server_error", "timeout", "Provider timed out."}
	case domain.Unavailable:
		return failure{503, "server_error", "provider_unavailable", "Provider unavailable."}
	case domain.Rejected:
		return failure{400, "invalid_request_error", "provider_rejected_request", "The provider rejected this request."}
	}
	// Rejected gateway credentials and exhausted accounts are the operator's
	// problem. The attempt log has the kind, so the client sees only a generic
	// failure.
	return failure{502, "server_error", "upstream_error", "Provider request failed."}
}
