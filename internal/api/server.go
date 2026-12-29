// Package api translates between OpenAI-compatible HTTP and the domain.
package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
)

type Completer interface {
	Complete(context.Context, domain.Request) (*domain.Response, error)
	// Stream also returns the resolved model ID.
	Stream(context.Context, domain.Request) (string, domain.Stream, error)
}

type Options struct {
	Ready     func() bool
	Completer Completer
	Models    func() map[string]domain.Model
	Logger    *slog.Logger
	// APIKey is required from /v1 callers unless it is empty.
	APIKey string
	// RequestTimeout bounds inference after the request body has been read.
	RequestTimeout time.Duration
}

type server struct {
	Options
	uploadTimeout, writeTimeout time.Duration
}

func NewHandler(o Options) http.Handler {
	return server{Options: o, uploadTimeout: uploadTimeout, writeTimeout: writeTimeout}.routes()
}

func (s server) routes() http.Handler {
	mux := http.NewServeMux()
	registerProbes(mux, s.Ready)
	mux.HandleFunc("/v1/chat/completions", s.handle(http.MethodPost, s.chat))
	mux.HandleFunc("/v1/models", s.handle(http.MethodGet, s.models))
	mux.HandleFunc("/v1/", s.handle("", func(x *exchange, _ *http.Request) {
		x.error(404, "invalid_request_error", "not_found", "Unknown API endpoint.")
	}))
	return mux
}

// codeAborted is only logged. It marks a handler that panicked.
const codeAborted = "aborted"

// exchange is one API request and the outcome recorded in its log line.
type exchange struct {
	http.ResponseWriter
	id             string
	status         int
	code           string // Public error code.
	internal       error  // Unexpected gateway error, never sent to the client.
	interrupted    bool   // Failed after a 200 status, other than by the client leaving.
	requestedModel string
}

func (x *exchange) WriteHeader(status int) {
	if x.status == 0 {
		x.status = status
	}
	x.ResponseWriter.WriteHeader(status)
}

// Unwrap lets http.ResponseController reach the connection.
func (x *exchange) Unwrap() http.ResponseWriter { return x.ResponseWriter }

// handle assigns the request ID, authenticates and logs every /v1 request.
// An empty method accepts any.
func (s server) handle(method string, next func(*exchange, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		x := &exchange{ResponseWriter: w, id: rand.Text()}
		x.Header().Set("X-Request-ID", x.id)
		defer func() { s.log(r, x, time.Since(start)) }()
		switch {
		case !s.authorized(r):
			x.Header().Set("WWW-Authenticate", "Bearer")
			x.error(401, "authentication_error", "invalid_api_key", "Missing or incorrect API key.")
		case method != "" && r.Method != method:
			x.Header().Set("Allow", method)
			x.error(405, "invalid_request_error", "method_not_allowed", "Use "+method+" for this endpoint.")
		default:
			next(x, r)
		}
	}
}

func (s server) authorized(r *http.Request) bool {
	if s.APIKey == "" {
		return true
	}
	scheme, key, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	// Hashing first keeps the comparison independent of the key's length.
	got, want := sha256.Sum256([]byte(key)), sha256.Sum256([]byte(s.APIKey))
	return strings.EqualFold(scheme, "Bearer") && subtle.ConstantTimeCompare(got[:], want[:]) == 1
}

func (s server) log(r *http.Request, x *exchange, elapsed time.Duration) {
	level := slog.LevelInfo
	if x.status == 0 { // The handler panicked. net/http logs the panic itself.
		level, x.code = slog.LevelError, codeAborted
	} else if x.status >= 500 || x.interrupted {
		level = slog.LevelError
	}
	attrs := []slog.Attr{
		slog.String("request_id", x.id),
		slog.String("method", r.Method),
		slog.String("route", r.Pattern),
		slog.Int("status", x.status),
		slog.Int64("duration_ms", elapsed.Milliseconds()),
	}
	if m := x.requestedModel; m != "" {
		// Client-supplied, so bound its size.
		attrs = append(attrs, slog.String("requested_model", strings.ToValidUTF8(m[:min(len(m), 100)], "")))
	}
	if x.code != "" {
		attrs = append(attrs, slog.String("error_code", x.code))
	}
	if x.internal != nil {
		attrs = append(attrs, slog.String("error", x.internal.Error()))
	}
	s.Logger.LogAttrs(r.Context(), level, "request", attrs...)
}

func (s server) models(x *exchange, _ *http.Request) {
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"` // Required by the format. Zero means unknown.
		OwnedBy string `json:"owned_by"`
	}
	models := s.Models()
	data := []model{}
	for _, name := range slices.Sorted(maps.Keys(models)) {
		data = append(data, model{ID: name, Object: "model", OwnedBy: models[name].Provider})
	}
	writeJSON(x, http.StatusOK, map[string]any{"object": "list", "data": data})
}
