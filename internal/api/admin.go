package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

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
	adminTimeout = 5 * time.Second
)

func (s server) registerAdmin(mux *http.ServeMux) {
	for path, m := range map[string]methods{
		"/admin/v1/organizations": {"GET": list(s.Projects.Organizations, wireOrganization), "POST": change(http.StatusCreated, s.createOrganization, wireOrganization)},
		"/admin/v1/teams":         {"GET": list(s.Projects.Teams, wireTeam), "POST": change(http.StatusCreated, s.createTeam, wireTeam)},
		"/admin/v1/projects":      {"GET": list(s.Projects.Projects, wireProject), "POST": change(http.StatusCreated, s.createProject, wireProject)},
		"/admin/v1/projects/{id}": {"PATCH": change(http.StatusOK, s.setLimits, wireProject)},
		"/admin/v1/keys":          {"GET": list(s.Projects.Keys, wireKey), "POST": s.createKey},
		"/admin/v1/keys/{id}":     {"DELETE": s.revokeKey},
		"/admin/v1/":              unknown,
	} {
		mux.HandleFunc(path, s.handle(s.authorizeAdmin, m))
	}
}

func (s server) authorizeAdmin(_ *exchange, r *http.Request) error { return matchKey(r, s.AdminKey) }

type organizationBody struct {
	Name string `json:"name"`
}

type teamBody struct {
	OrganizationID string `json:"organization_id"`
	Name           string `json:"name"`
}

type projectBody struct {
	TeamID string `json:"team_id"`
	Name   string `json:"name"`
	limitsBody
}

type limitsBody struct {
	RequestsPerMinute  int `json:"requests_per_minute"`
	TokensPerMinute    int `json:"tokens_per_minute"`
	ConcurrentRequests int `json:"concurrent_requests"`
}

type keyBody struct {
	ProjectID string `json:"project_id"`
	Name      string `json:"name"`
}

func (s server) createOrganization(ctx context.Context, _ string, b organizationBody) (domain.Organization, error) {
	if err := domain.ValidateName(b.Name); err != nil {
		return domain.Organization{}, err
	}
	return s.Projects.CreateOrganization(ctx, b.Name)
}

func (s server) createTeam(ctx context.Context, _ string, b teamBody) (domain.Team, error) {
	if err := domain.ValidateName(b.Name); err != nil {
		return domain.Team{}, err
	}
	return s.Projects.CreateTeam(ctx, b.OrganizationID, b.Name)
}

func (s server) createProject(ctx context.Context, _ string, b projectBody) (domain.Project, error) {
	limits := domain.Limits(b.limitsBody)
	if err := errors.Join(domain.ValidateName(b.Name), limits.Validate()); err != nil {
		return domain.Project{}, err
	}
	return s.Projects.CreateProject(ctx, b.TeamID, b.Name, limits)
}

func (s server) setLimits(ctx context.Context, project string, b limitsBody) (domain.Project, error) {
	limits := domain.Limits(b)
	if err := limits.Validate(); err != nil {
		return domain.Project{}, err
	}
	return s.Projects.SetLimits(ctx, project, limits)
}

// createKey answers with the secret as well, which must not be cached.
func (s server) createKey(x *exchange, r *http.Request) {
	x.Header().Set("Cache-Control", "no-store")
	var secret string
	create := func(ctx context.Context, _ string, b keyBody) (key domain.Key, err error) {
		if err := domain.ValidateName(b.Name); err != nil {
			return domain.Key{}, err
		}
		key, secret, err = s.Projects.CreateKey(ctx, b.ProjectID, b.Name)
		return key, err
	}
	change(http.StatusCreated, create, func(k domain.Key) map[string]any {
		body := wireKey(k)
		body["key"] = secret
		return body
	})(x, r)
}

func (s server) revokeKey(x *exchange, r *http.Request) {
	respond(x, r, http.StatusOK, wireKey, func(ctx context.Context) (domain.Key, error) {
		return s.Projects.RevokeKey(ctx, r.PathValue("id"))
	})
}

// change handles a request whose body creates or changes a resource. The
// operation also gets the ID from the path, if there is one.
func change[B, T any](status int, operation func(ctx context.Context, id string, body B) (T, error), wire func(T) map[string]any) func(*exchange, *http.Request) {
	return func(x *exchange, r *http.Request) {
		var body B
		if !read(x, r, &body) {
			return
		}
		respond(x, r, status, wire, func(ctx context.Context) (T, error) { return operation(ctx, r.PathValue("id"), body) })
	}
}

func list[T any](get func(context.Context) ([]T, error), wire func(T) map[string]any) func(*exchange, *http.Request) {
	return func(x *exchange, r *http.Request) {
		respond(x, r, http.StatusOK, func(items []T) map[string]any {
			data := make([]map[string]any, len(items))
			for i, item := range items {
				data[i] = wire(item)
			}
			return map[string]any{"data": data}
		}, get)
	}
}

// respond runs an operation within its time limit and answers with the result.
func respond[T any](x *exchange, r *http.Request, status int, wire func(T) map[string]any, operation func(context.Context) (T, error)) {
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	result, err := operation(ctx)
	if err != nil {
		x.fail(err)
		return
	}
	body := wire(result)
	x.resource, _ = body["id"].(string) // A list has none.
	writeJSON(x, status, body)
}

// read decodes a management request, or answers it and returns false.
func read(x *exchange, r *http.Request, target any) bool {
	if !x.acceptJSON(r) {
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
