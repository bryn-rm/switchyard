package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
)

const adminKey = "admin-key"

// tenants is a store with one key. It notes the last change.
type tenants struct {
	err  error
	last string
}

func (s *tenants) Authenticate(_ context.Context, key string) (domain.Caller, error) {
	if s.err != nil {
		return domain.Caller{}, s.err
	}
	if key != "sw_good" {
		return domain.Caller{}, domain.ErrInvalidKey
	}
	return domain.Caller{ProjectID: "proj_1", KeyID: "key_1"}, nil
}

func (s *tenants) note(args ...any) { s.last = strings.TrimSpace(fmt.Sprintln(args...)) }

func (s *tenants) CreateOrganization(_ context.Context, name string) (domain.Organization, error) {
	s.note("org", name)
	return domain.Organization{ID: "org_1", Name: name}, s.err
}
func (s *tenants) Organizations(context.Context) ([]domain.Organization, error) { return nil, s.err }
func (s *tenants) CreateTeam(_ context.Context, org, name string) (domain.Team, error) {
	s.note("team", org, name)
	return domain.Team{ID: "team_1", OrganizationID: org, Name: name}, s.err
}
func (s *tenants) Teams(context.Context) ([]domain.Team, error) {
	return []domain.Team{{ID: "team_1"}}, s.err
}
func (s *tenants) CreateProject(_ context.Context, team, name string, l domain.Limits) (domain.Project, error) {
	s.note("project", team, name, l)
	return domain.Project{ID: "proj_1", TeamID: team, Name: name, Limits: l}, s.err
}
func (s *tenants) Projects(context.Context) ([]domain.Project, error) {
	return []domain.Project{{ID: "proj_1"}}, s.err
}
func (s *tenants) SetLimits(_ context.Context, id string, l domain.Limits) (domain.Project, error) {
	s.note("limits", id, l)
	return domain.Project{ID: id, Limits: l}, s.err
}
func (s *tenants) CreateKey(_ context.Context, project, name string) (domain.Key, string, error) {
	s.note("key", project, name)
	return domain.Key{ID: "key_1", ProjectID: project, Name: name, Prefix: "sw_go"}, "sw_good", s.err
}
func (s *tenants) Keys(context.Context) ([]domain.Key, error) {
	return []domain.Key{{ID: "key_1", Prefix: "sw_go"}}, s.err
}
func (s *tenants) RevokeKey(_ context.Context, id string) (domain.Key, error) {
	s.note("revoke", id)
	now := time.Now()
	return domain.Key{ID: id, Revoked: &now}, s.err
}

func shared(f completeFunc) (http.Handler, *tenants, *bytes.Buffer) {
	s, logs := &tenants{}, &bytes.Buffer{}
	o := options(f)
	o.Models = func() map[string]domain.Model { return nil }
	o.APIKey, o.AdminKey, o.Projects = "old-shared-key", adminKey, s
	o.Logger = slog.New(slog.NewJSONHandler(logs, nil))
	return NewHandler(o), s, logs
}

func send(h http.Handler, key, method, target, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestProjectKeys(t *testing.T) {
	var got *domain.Caller
	h, store, logs := shared(func(_ context.Context, r domain.Request) (*domain.Response, error) {
		got = r.Caller
		return answer("ok"), nil
	})
	if w := send(h, "sw_good", "POST", path, valid); w.Code != 200 || got == nil || got.ProjectID != "proj_1" || got.KeyID != "key_1" {
		t.Errorf("project key: %d %+v", w.Code, got)
	}
	if !strings.Contains(logs.String(), `"project_id":"proj_1","key_id":"key_1"`) || strings.Contains(logs.String(), "sw_good") {
		t.Errorf("logged %s", logs)
	}
	got = nil
	for _, key := range []string{"", "sw_bad", "old-shared-key", adminKey} {
		for _, target := range []string{path, "/v1/models", "/v1/x"} {
			if w := send(h, key, "POST", target, valid); w.Code != 401 || errorCode(t, w) != "invalid_api_key" || w.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Errorf("%q on %s: %d", key, target, w.Code)
			}
		}
	}
	store.err = fmt.Errorf("%w: connection refused", domain.ErrStateUnavailable)
	if w := send(h, "sw_good", "POST", path, valid); w.Code != 503 || errorCode(t, w) != "gateway_unavailable" || strings.Contains(w.Body.String(), "refused") {
		t.Errorf("store down: %d %s", w.Code, w.Body)
	}
	if got != nil || !strings.Contains(logs.String(), "connection refused") {
		t.Errorf("called for %+v, logged %s", got, logs)
	}
}

func TestLimitErrors(t *testing.T) {
	seen := map[string]bool{}
	for _, limit := range []string{"requests", "tokens", "concurrency"} {
		h, _, _ := shared(func(context.Context, domain.Request) (*domain.Response, error) {
			return nil, &domain.LimitError{Limit: limit, RetryAfter: 1200 * time.Millisecond}
		})
		w := send(h, "sw_good", "POST", path, valid)
		if w.Code != 429 || errorCode(t, w) != "project_limit_exceeded" || w.Header().Get("Retry-After") != "2" || seen[w.Body.String()] {
			t.Errorf("%s: %d %v %s", limit, w.Code, w.Header(), w.Body)
		}
		seen[w.Body.String()] = true
	}
}

func TestAdminAccess(t *testing.T) {
	h, store, _ := shared(nil)
	routes := map[string]string{"/admin/v1/organizations": "POST", "/admin/v1/teams": "POST", "/admin/v1/projects": "POST",
		"/admin/v1/projects/proj_1": "PATCH", "/admin/v1/keys": "POST", "/admin/v1/keys/key_1": "DELETE", "/admin/v1/nope": "GET"}
	for target, method := range routes {
		for _, key := range []string{"", "sw_good", "old-shared-key", adminKey + "x"} {
			for _, m := range []string{"GET", method} {
				if w := send(h, key, m, target, `{"name":"x"}`); w.Code != 401 || w.Header().Get("WWW-Authenticate") != "Bearer" {
					t.Errorf("%q %s %s: %d", key, m, target, w.Code)
				}
			}
		}
	}
	if store.last != "" {
		t.Errorf("changed %q", store.last)
	}
	if w := send(h, adminKey, "GET", "/admin/v1/nope", ""); w.Code != 404 {
		t.Errorf("unknown endpoint: %d", w.Code)
	}
	if w := send(h, adminKey, "PUT", "/admin/v1/keys", ""); w.Code != 405 || w.Header().Get("Allow") != "GET, POST" {
		t.Errorf("method: %d %v", w.Code, w.Header())
	}

	// An empty admin key must not match an empty header.
	o := options(nil)
	o.Projects = &tenants{}
	r := httptest.NewRequest("GET", "/admin/v1/keys", nil)
	r.Header.Set("Authorization", "Bearer ")
	w := httptest.NewRecorder()
	if NewHandler(o).ServeHTTP(w, r); w.Code != 401 {
		t.Errorf("no admin key configured: %d", w.Code)
	}
	o.Projects = nil
	if w := send(NewHandler(o), "", "GET", "/admin/v1/keys", ""); w.Code != 404 || strings.Contains(w.Body.String(), "{") {
		t.Errorf("without projects: %d %s", w.Code, w.Body)
	}
}

func TestAdminRequests(t *testing.T) {
	h, store, logs := shared(nil)
	const limits = `"requests_per_minute":1,"tokens_per_minute":2,"concurrent_requests":3`
	for _, tc := range []struct {
		method, target, body string
		status               int
		change, want         string
	}{
		{"POST", "organizations", `{"name":"Acme"}`, 201, "org Acme", `"id":"org_1"`},
		{"GET", "organizations", "", 200, "", `{"data":[]}`},
		{"POST", "teams", `{"organization_id":"org_1","name":"Søk"}`, 201, "team org_1 Søk", `"organization_id":"org_1"`},
		{"GET", "teams", "", 200, "", `"id":"team_1"`},
		{"POST", "projects", `{"team_id":"team_1","name":"a",` + limits + `}`, 201, "project team_1 a {1 2 3}", limits[:len(`"requests_per_minute":1`)]},
		{"GET", "projects", "", 200, "", `"id":"proj_1"`},
		{"PATCH", "projects/proj_1", `{` + limits + `}`, 200, "limits proj_1 {1 2 3}", `"tokens_per_minute":2`},
		{"POST", "keys", `{"project_id":"proj_1","name":"ci"}`, 201, "key proj_1 ci", `"key":"sw_good"`},
		{"GET", "keys", "", 200, "", `"revoked_at":null`},
		{"DELETE", "keys/key_1", "", 200, "revoke key_1", `"id":"key_1"`},

		{"POST", "organizations", `{"name":""}`, 400, "", "invalid_request"},
		{"POST", "organizations", `{"name":" a"}`, 400, "", "invalid_request"},
		{"POST", "organizations", `{"name":"a\u0000"}`, 400, "", "invalid_request"},
		{"POST", "organizations", `{"name":"` + strings.Repeat("é", 101) + `"}`, 400, "", "invalid_request"},
		{"POST", "organizations", `{"name":"a","x":1}`, 400, "", "invalid_request"},
		{"POST", "organizations", `{"name":"` + strings.Repeat("a", maxAdminBody) + `"}`, 400, "", "invalid_request"},
		{"POST", "teams", `{"organization_id":"org_1"}`, 400, "", "invalid_request"},
		{"POST", "projects", `{"team_id":"team_1","name":"a"}`, 400, "", "requests_per_minute"},
		{"POST", "projects", `{"team_id":"team_1",` + limits + `}`, 400, "", "name must"},
		{"POST", "projects", `{"team_id":"team_1"}`, 400, "", "name must"},
		{"PATCH", "projects/proj_1", `{"requests_per_minute":5}`, 400, "", "tokens_per_minute"},
		{"PATCH", "projects/proj_1", `{"requests_per_minute":1,"tokens_per_minute":1000000001,"concurrent_requests":1}`, 400, "", "invalid_request"},
		{"POST", "keys", `{"project_id":"proj_1"}`, 400, "", "invalid_request"},
	} {
		store.last = ""
		w := send(h, adminKey, tc.method, "/admin/v1/"+tc.target, tc.body)
		if w.Code != tc.status || store.last != tc.change || !strings.Contains(w.Body.String(), tc.want) || !json.Valid(w.Body.Bytes()) {
			t.Errorf("%s %s %.60s: %d %q %s", tc.method, tc.target, tc.body, w.Code, store.last, w.Body)
		}
		if tc.method == "GET" && strings.Contains(w.Body.String(), `"key"`) {
			t.Errorf("a list shows a secret: %s", w.Body)
		}
	}
	if !strings.Contains(logs.String(), `"resource_id":"key_1"`) || strings.Contains(logs.String(), "sw_good") || strings.Contains(logs.String(), adminKey) {
		t.Errorf("logged %s", logs)
	}

	for err, status := range map[error]int{domain.ErrNotFound: 404, domain.ErrConflict: 409, domain.ErrStateUnavailable: 503, errors.New("secret"): 500} {
		store.err = err
		w := send(h, adminKey, "POST", "/admin/v1/keys", `{"project_id":"proj_1","name":"ci"}`)
		if w.Code != status || strings.Contains(w.Body.String(), "sw_good") || strings.Contains(w.Body.String(), "secret") {
			t.Errorf("%v: %d %s", err, w.Code, w.Body)
		}
	}
	store.err = nil
	r := httptest.NewRequest("POST", "/admin/v1/organizations", strings.NewReader(`{"name":"a"}`))
	r.Header.Set("Authorization", "Bearer "+adminKey)
	w := httptest.NewRecorder()
	if h.ServeHTTP(w, r); w.Code != 415 {
		t.Errorf("without a content type: %d", w.Code)
	}
}
