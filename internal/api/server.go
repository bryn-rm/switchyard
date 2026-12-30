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
	// APIKey is the one key for /v1. Empty disables authentication. Projects
	// replaces it.
	APIKey string
	// Projects enables project keys on /v1 and the management API, which only
	// AdminKey opens. Nil disables both.
	Projects Projects
	AdminKey string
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
	mux.HandleFunc("/v1/chat/completions", s.handle(s.authorize, methods{"POST": s.chat}))
	mux.HandleFunc("/v1/models", s.handle(s.authorize, methods{"GET": s.models}))
	mux.HandleFunc("/v1/", s.handle(s.authorize, unknown))
	if s.Projects != nil {
		s.registerAdmin(mux)
	}
	return mux
}

// methods maps HTTP methods to handlers. An empty one accepts any.
type methods map[string]func(*exchange, *http.Request)

var unknown = methods{"": func(x *exchange, _ *http.Request) {
	x.error(http.StatusNotFound, invalidRequest, "not_found", "Unknown API endpoint.")
}}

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
	caller         *domain.Caller // Set by project keys.
	resource       string         // ID that a management request created or changed.
}

func (x *exchange) WriteHeader(status int) {
	if x.status == 0 {
		x.status = status
	}
	x.ResponseWriter.WriteHeader(status)
}

// Unwrap lets http.ResponseController reach the connection.
func (x *exchange) Unwrap() http.ResponseWriter { return x.ResponseWriter }

// authTimeout bounds the lookup of a key.
const authTimeout = 2 * time.Second

// handle assigns the request ID, authorizes and logs every API request.
func (s server) handle(authorize func(*exchange, *http.Request) error, m methods) http.HandlerFunc {
	allow := strings.Join(slices.Sorted(maps.Keys(m)), ", ")
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		x := &exchange{ResponseWriter: w, id: rand.Text()}
		x.Header().Set("X-Request-ID", x.id)
		defer func() { s.log(r, x, time.Since(start)) }()
		if err := authorize(x, r); err != nil {
			x.fail(err)
			return
		}
		next := m[r.Method]
		if next == nil {
			next = m[""]
		}
		if next == nil {
			x.Header().Set("Allow", allow)
			x.error(http.StatusMethodNotAllowed, invalidRequest, "method_not_allowed", "Use "+allow+" for this endpoint.")
			return
		}
		next(x, r)
	}
}

// authorize admits callers to /v1. A project key also names its project.
func (s server) authorize(x *exchange, r *http.Request) error {
	if s.Projects == nil {
		if s.APIKey == "" {
			return nil
		}
		return matchKey(r, s.APIKey)
	}
	key, ok := bearer(r)
	if !ok {
		return domain.ErrInvalidKey
	}
	ctx, cancel := context.WithTimeout(r.Context(), authTimeout)
	defer cancel()
	caller, err := s.Projects.Authenticate(ctx, key)
	if err != nil {
		if r.Context().Err() != nil {
			return r.Context().Err()
		}
		return err
	}
	x.caller = &caller
	return nil
}

func bearer(r *http.Request) (string, bool) {
	scheme, key, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	return key, strings.EqualFold(scheme, "Bearer")
}

func matchKey(r *http.Request, want string) error {
	key, ok := bearer(r)
	// Hashing first keeps the comparison independent of the key's length.
	a, b := sha256.Sum256([]byte(key)), sha256.Sum256([]byte(want))
	if !ok || want == "" || subtle.ConstantTimeCompare(a[:], b[:]) != 1 {
		return domain.ErrInvalidKey
	}
	return nil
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
	if c := x.caller; c != nil {
		attrs = append(attrs, slog.String("project_id", c.ProjectID), slog.String("key_id", c.KeyID))
	}
	if x.resource != "" {
		attrs = append(attrs, slog.String("resource_id", x.resource))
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
