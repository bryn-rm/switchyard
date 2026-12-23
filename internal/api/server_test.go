package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bryn-rm/switchyard/internal/domain"
)

func TestAuthentication(t *testing.T) {
	o := options(func(context.Context, domain.Request) (*domain.Response, error) { return answer("ok"), nil })
	o.Ready = func() bool { return true }
	o.Models = func() map[string]domain.Model { return nil }
	o.APIKey = "correct-key"
	h := NewHandler(o)
	for header, ok := range map[string]bool{
		"": false, "Bearer": false, "Bearer ": false, "Bearer wrong": false, "Bearer correct-key-and-more": false,
		"Basic correct-key": false, "correct-key": false, "Bearer correct-key": true, "bearer correct-key": true,
	} {
		for _, target := range []string{"/v1/models", "/v1/unknown", path} {
			method := "GET"
			if target == path {
				method = "POST"
			}
			r := httptest.NewRequest(method, target, strings.NewReader(valid))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", header)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if ok == (w.Code == 401) {
				t.Errorf("%q on %s: %d", header, target, w.Code)
			}
			if !ok && (errorCode(t, w) != "invalid_api_key" || w.Header().Get("WWW-Authenticate") != "Bearer" || w.Header().Get("X-Request-ID") == "") {
				t.Errorf("%q on %s: %v %s", header, target, w.Header(), w.Body)
			}
		}
	}
	for _, probe := range []string{"/healthz", "/readyz"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", probe, nil))
		if w.Code != 200 {
			t.Errorf("%s requires a key: %d", probe, w.Code)
		}
	}
}

func TestModelsAndUnknownRoutes(t *testing.T) {
	o := options(nil)
	o.Models = func() map[string]domain.Model {
		m := domain.Model{ID: "p/chat", Provider: "p"}
		return map[string]domain.Model{"p/chat": m, "auto": m}
	}
	h := NewHandler(o)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/v1/models", nil))
	want := `{"data":[{"id":"auto","object":"model","created":0,"owned_by":"p"},{"id":"p/chat","object":"model","created":0,"owned_by":"p"}],"object":"list"}`
	if got := strings.TrimSpace(w.Body.String()); w.Code != 200 || got != want {
		t.Errorf("models: %d %s", w.Code, got)
	}
	for _, tc := range []struct {
		method, target string
		status         int
	}{{"POST", "/v1/models", 405}, {"GET", "/v1/nope", 404}, {"POST", "/v1/embeddings", 404}} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(tc.method, tc.target, nil))
		if w.Code != tc.status || !json.Valid(w.Body.Bytes()) || w.Header().Get("X-Request-ID") == "" {
			t.Errorf("%s %s: %d %s", tc.method, tc.target, w.Code, w.Body)
		}
	}
}
