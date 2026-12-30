package api

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bryn-rm/switchyard/internal/domain"
)

// Projects stores the tenants and their keys. Errors are domain errors.
type Projects interface {
	// Authenticate returns ErrInvalidKey for unknown and revoked keys.
	Authenticate(ctx context.Context, key string) (domain.Caller, error)

	CreateOrganization(ctx context.Context, name string) (domain.Organization, error)
	Organizations(context.Context) ([]domain.Organization, error)
	CreateTeam(ctx context.Context, organization, name string) (domain.Team, error)
	Teams(context.Context) ([]domain.Team, error)
	CreateProject(ctx context.Context, team, name string, l domain.Limits) (domain.Project, error)
	Projects(context.Context) ([]domain.Project, error)
	SetLimits(ctx context.Context, project string, l domain.Limits) (domain.Project, error)
	// CreateKey also returns the secret, which is not stored.
	CreateKey(ctx context.Context, project, name string) (domain.Key, string, error)
	Keys(context.Context) ([]domain.Key, error)
	RevokeKey(ctx context.Context, id string) (domain.Key, error)
}

const (
	maxAdminBody = 16 << 10
	maxName      = 100
	maxLimit     = 1_000_000_000
	adminTimeout = 5 * time.Second
)

func (s server) registerAdmin(mux *http.ServeMux) {
	for path, m := range map[string]methods{
		"/admin/v1/organizations": {"GET": list(s.Projects.Organizations, wireOrganization), "POST": s.createOrganization},
		"/admin/v1/teams":         {"GET": list(s.Projects.Teams, wireTeam), "POST": s.createTeam},
		"/admin/v1/projects":      {"GET": list(s.Projects.Projects, wireProject), "POST": s.createProject},
		"/admin/v1/projects/{id}": {"PATCH": s.setLimits},
		"/admin/v1/keys":          {"GET": list(s.Projects.Keys, wireKey), "POST": s.createKey},
		"/admin/v1/keys/{id}":     {"DELETE": s.revokeKey},
		"/admin/v1/":              unknown,
	} {
		mux.HandleFunc(path, s.handle(s.authorizeAdmin, m))
	}
}

func (s server) authorizeAdmin(_ *exchange, r *http.Request) error { return matchKey(r, s.AdminKey) }

type wireLimits struct {
	RequestsPerMinute  int `json:"requests_per_minute"`
	TokensPerMinute    int `json:"tokens_per_minute"`
	ConcurrentRequests int `json:"concurrent_requests"`
}

// check requires every limit, so that none is left open by accident.
func (l wireLimits) check() (domain.Limits, error) {
	for _, n := range []int{l.RequestsPerMinute, l.TokensPerMinute, l.ConcurrentRequests} {
		if n < 1 || n > maxLimit {
			return domain.Limits{}, domain.ErrLimits
		}
	}
	return domain.Limits(l), nil
}

func checkName(name string) error {
	if name == "" || utf8.RuneCountInString(name) > maxName || strings.TrimSpace(name) != name || strings.ContainsFunc(name, unicode.IsControl) {
		return domain.ErrName
	}
	return nil
}

func (s server) createOrganization(x *exchange, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if !read(x, r, &body) {
		return
	}
	if err := checkName(body.Name); err != nil {
		x.fail(err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	o, err := s.Projects.CreateOrganization(ctx, body.Name)
	x.created(o.ID, wireOrganization(o), err)
}

func (s server) createTeam(x *exchange, r *http.Request) {
	var body struct {
		OrganizationID string `json:"organization_id"`
		Name           string `json:"name"`
	}
	if !read(x, r, &body) {
		return
	}
	if err := checkName(body.Name); err != nil {
		x.fail(err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	t, err := s.Projects.CreateTeam(ctx, body.OrganizationID, body.Name)
	x.created(t.ID, wireTeam(t), err)
}

func (s server) createProject(x *exchange, r *http.Request) {
	var body struct {
		TeamID string `json:"team_id"`
		Name   string `json:"name"`
		wireLimits
	}
	if !read(x, r, &body) {
		return
	}
	limits, err := body.check()
	if err = errors.Join(checkName(body.Name), err); err != nil {
		x.fail(err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	p, err := s.Projects.CreateProject(ctx, body.TeamID, body.Name, limits)
	x.created(p.ID, wireProject(p), err)
}

func (s server) setLimits(x *exchange, r *http.Request) {
	var body wireLimits
	if !read(x, r, &body) {
		return
	}
	limits, err := body.check()
	if err != nil {
		x.fail(err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	p, err := s.Projects.SetLimits(ctx, r.PathValue("id"), limits)
	x.changed(p.ID, wireProject(p), err)
}

func (s server) createKey(x *exchange, r *http.Request) {
	var body struct {
		ProjectID string `json:"project_id"`
		Name      string `json:"name"`
	}
	if !read(x, r, &body) {
		return
	}
	if err := checkName(body.Name); err != nil {
		x.fail(err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	k, secret, err := s.Projects.CreateKey(ctx, body.ProjectID, body.Name)
	wire := wireKey(k)
	wire["key"] = secret
	x.Header().Set("Cache-Control", "no-store")
	x.created(k.ID, wire, err)
}

func (s server) revokeKey(x *exchange, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	k, err := s.Projects.RevokeKey(ctx, r.PathValue("id"))
	x.changed(k.ID, wireKey(k), err)
}

func (x *exchange) created(id string, body map[string]any, err error) { x.result(201, id, body, err) }
func (x *exchange) changed(id string, body map[string]any, err error) { x.result(200, id, body, err) }

func (x *exchange) result(status int, id string, body map[string]any, err error) {
	if err != nil {
		x.fail(err)
		return
	}
	x.resource = id
	writeJSON(x, status, body)
}

func list[T any](get func(context.Context) ([]T, error), wire func(T) map[string]any) func(*exchange, *http.Request) {
	return func(x *exchange, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
		defer cancel()
		items, err := get(ctx)
		if err != nil {
			x.fail(err)
			return
		}
		data := make([]map[string]any, len(items))
		for i, item := range items {
			data[i] = wire(item)
		}
		writeJSON(x, http.StatusOK, map[string]any{"data": data})
	}
}

// read decodes a management request, or answers it and returns false.
func read(x *exchange, r *http.Request, target any) bool {
	if media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); media != "application/json" {
		x.error(415, "invalid_request_error", "unsupported_media_type", "Expected application/json.")
		return false
	}
	data, err := io.ReadAll(http.MaxBytesReader(x, r.Body, maxAdminBody))
	if err != nil {
		x.fail(errBody)
		return false
	}
	if err := decode(data, target); err != nil {
		x.fail(err)
		return false
	}
	return true
}

func wireOrganization(o domain.Organization) map[string]any {
	return map[string]any{"id": o.ID, "name": o.Name, "created_at": o.Created}
}

func wireTeam(t domain.Team) map[string]any {
	return map[string]any{"id": t.ID, "organization_id": t.OrganizationID, "name": t.Name, "created_at": t.Created}
}

func wireProject(p domain.Project) map[string]any {
	return map[string]any{"id": p.ID, "team_id": p.TeamID, "name": p.Name, "created_at": p.Created,
		"requests_per_minute": p.Limits.RequestsPerMinute, "tokens_per_minute": p.Limits.TokensPerMinute, "concurrent_requests": p.Limits.ConcurrentRequests}
}

func wireKey(k domain.Key) map[string]any {
	return map[string]any{"id": k.ID, "project_id": k.ProjectID, "name": k.Name, "prefix": k.Prefix, "created_at": k.Created, "revoked_at": k.Revoked}
}
