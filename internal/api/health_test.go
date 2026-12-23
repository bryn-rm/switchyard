package api

import (
	"net/http/httptest"
	"testing"
)

func TestHealth(t *testing.T) {
	var ready bool
	handler := NewHandler(Options{Ready: func() bool { return ready }})
	for _, tc := range []struct {
		method, path string
		ready        bool
		status       int
		body         string
	}{
		{"GET", "/healthz", true, 200, "ok\n"},
		{"GET", "/readyz", true, 200, "ready\n"},
		{"GET", "/readyz", false, 503, "not ready\n"},
		{"GET", "/healthz", false, 200, "ok\n"},
		{"POST", "/healthz", true, 405, ""},
		{"POST", "/readyz", true, 405, ""},
		{"GET", "/unknown", true, 404, ""},
	} {
		ready = tc.ready
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.status || (tc.body != "" && w.Body.String() != tc.body) {
			t.Errorf("%s %s (ready=%t): got %d %q, want %d %q", tc.method, tc.path, ready, w.Code, w.Body.String(), tc.status, tc.body)
		}
	}
}
