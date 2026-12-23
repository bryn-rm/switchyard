package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/bryn-rm/switchyard/internal/domain"
)

func writeError(w http.ResponseWriter, status int, kind, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{
		"type": kind, "code": code, "message": message, "param": nil,
	}})
}

// Never expose an arbitrary upstream error string or a request body.
func writeFailure(w http.ResponseWriter, err error) {
	for _, e := range []error{
		errBadJSON, errConflictingLimits, domain.ErrModelRequired, domain.ErrMessages,
		domain.ErrTemperature, domain.ErrMaxTokens, domain.ErrTools,
	} {
		if errors.Is(err, e) {
			writeError(w, 400, "invalid_request_error", "invalid_request", e.Error())
			return
		}
	}
	var pe *domain.ProviderError
	switch {
	case errors.Is(err, domain.ErrModelNotFound):
		writeError(w, 404, "invalid_request_error", "model_not_found", domain.ErrModelNotFound.Error())
	case errors.Is(err, domain.ErrUnsupported):
		writeError(w, 400, "invalid_request_error", "unsupported_feature", domain.ErrUnsupported.Error())
	case errors.Is(err, domain.ErrContextLength):
		writeError(w, 400, "invalid_request_error", "context_length_exceeded", domain.ErrContextLength.Error())
	case errors.Is(err, context.Canceled):
		writeError(w, 408, "request_error", "request_cancelled", "Request cancelled.")
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, 504, "server_error", "timeout", "Request timed out.")
	case errors.As(err, &pe):
		switch pe.Kind {
		case domain.RateLimited:
			writeError(w, 429, "rate_limit_error", "rate_limit_exceeded", "Provider rate limit exceeded.")
		case domain.Timeout:
			writeError(w, 504, "server_error", "timeout", "Provider timed out.")
		case domain.Unavailable:
			writeError(w, 503, "server_error", "provider_unavailable", "Provider unavailable.")
		default:
			writeError(w, 502, "server_error", "upstream_error", "Provider request failed.")
		}
	default:
		writeError(w, 500, "server_error", "internal_error", "Internal gateway error.")
	}
}
