package api

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
)

// Public error types, as OpenAI's SDKs know them.
const (
	invalidRequest = "invalid_request_error"
	authentication = "authentication_error"
	rateLimited    = "rate_limit_error"
	requestError   = "request_error"
	serverError    = "server_error"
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
		return failure{http.StatusUnauthorized, authentication, "invalid_api_key", "Missing or incorrect API key."}
	case errors.As(err, &le):
		return failure{http.StatusTooManyRequests, rateLimited, "project_limit_exceeded", limitMessage(le.Limit)}
	case errors.Is(err, domain.ErrNotFound):
		return failure{http.StatusNotFound, invalidRequest, "not_found", "The resource, or the parent it names, does not exist."}
	case errors.Is(err, domain.ErrConflict):
		return failure{http.StatusConflict, invalidRequest, "already_exists", "This name is already in use there."}
	case errors.Is(err, domain.ErrStateUnavailable):
		x.internal = err
		return failure{http.StatusServiceUnavailable, serverError, "gateway_unavailable", "The gateway cannot check access or limits at the moment."}
	case errors.Is(err, domain.ErrModelNotFound):
		return failure{http.StatusNotFound, invalidRequest, "model_not_found", domain.ErrModelNotFound.Error()}
	case errors.Is(err, domain.ErrUnsupported):
		return failure{http.StatusBadRequest, invalidRequest, "unsupported_feature", domain.ErrUnsupported.Error()}
	case errors.Is(err, domain.ErrContextLength):
		return failure{http.StatusBadRequest, invalidRequest, "context_length_exceeded", domain.ErrContextLength.Error()}
	case errors.As(err, &re):
		message := re.Error()
		if re == domain.ErrLimits { // Clients know the limits by their JSON names.
			message = "requests_per_minute, tokens_per_minute and concurrent_requests must be from 1 to 1000000000"
		}
		return failure{http.StatusBadRequest, invalidRequest, "invalid_request", message}
	case errors.Is(err, context.Canceled):
		return failure{http.StatusRequestTimeout, requestError, "request_cancelled", "Request cancelled."}
	case errors.Is(err, context.DeadlineExceeded):
		return failure{http.StatusGatewayTimeout, serverError, "timeout", "Request timed out."}
	case errors.As(err, &pe):
		return describeProvider(pe)
	}
	x.internal = err
	return failure{http.StatusInternalServerError, serverError, "internal_error", "Internal gateway error."}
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
		return failure{http.StatusTooManyRequests, rateLimited, "rate_limit_exceeded", "Provider rate limit exceeded."}
	case domain.Timeout:
		return failure{http.StatusGatewayTimeout, serverError, "timeout", "Provider timed out."}
	case domain.Unavailable:
		return failure{http.StatusServiceUnavailable, serverError, "provider_unavailable", "Provider unavailable."}
	case domain.Rejected:
		return failure{http.StatusBadRequest, invalidRequest, "provider_rejected_request", "The provider rejected this request."}
	}
	// Rejected gateway credentials and exhausted accounts are the operator's
	// problem. The attempt log has the kind, so the client sees only a generic
	// failure.
	return failure{http.StatusBadGateway, serverError, "upstream_error", "Provider request failed."}
}
