package upstream

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
)

func post(t *testing.T, handler http.HandlerFunc) (string, error) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := NewClient(http.Header{"X-Key": {"secret"}}, "X-Request-Id", nil)
	return c.Post(t.Context(), server.URL, map[string]string{"prompt": "private"}, &struct{ OK bool }{})
}

func TestStatusClassification(t *testing.T) {
	for status, want := range map[int]domain.ProviderError{
		301: {Kind: domain.UpstreamFailure},
		400: {Kind: domain.Rejected},
		401: {Kind: domain.AuthFailed},
		402: {Kind: domain.QuotaExhausted},
		403: {Kind: domain.AuthFailed},
		408: {Kind: domain.Timeout, Retryable: true, RetryAfter: 3 * time.Second},
		413: {Kind: domain.Rejected},
		429: {Kind: domain.RateLimited, Retryable: true, RetryAfter: 3 * time.Second},
		500: {Kind: domain.Unavailable, Retryable: true, RetryAfter: 3 * time.Second},
		503: {Kind: domain.Unavailable, Retryable: true, RetryAfter: 3 * time.Second},
		504: {Kind: domain.Timeout, Retryable: true, RetryAfter: 3 * time.Second},
		529: {Kind: domain.Unavailable, Retryable: true, RetryAfter: 3 * time.Second},
	} {
		for _, final := range []bool{false, true} {
			_, err := post(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "3")
				w.Header().Set("X-Request-Id", "up-1")
				if final {
					w.Header().Set("X-Should-Retry", "false")
				}
				w.WriteHeader(status)
				w.Write([]byte("echo of private"))
			})
			want := want
			want.UpstreamID = "up-1"
			if final {
				want.Retryable, want.RetryAfter = false, 0
			}
			var pe *domain.ProviderError
			if !errors.As(err, &pe) || *pe != want {
				t.Errorf("%d, final %v: got %+v, want %+v", status, final, err, want)
			}
			if err != nil && strings.Contains(err.Error(), "private") {
				t.Errorf("%d: error holds the upstream body", status)
			}
		}
	}
	if _, err := post(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) }); err != domain.ErrModelNotFound {
		t.Errorf("404: %v", err)
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("credentials followed a redirect")
	}))
	defer elsewhere.Close()
	_, err := post(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL, http.StatusTemporaryRedirect)
	})
	if err == nil {
		t.Error("redirect accepted")
	}
}

func TestBrokenResponses(t *testing.T) {
	for name, tc := range map[string]struct {
		handler http.HandlerFunc
		want    domain.ProviderError
	}{
		"not JSON": {func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("<html>")) },
			domain.ProviderError{Kind: domain.UpstreamFailure}},
		"trailing data": {func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}{}")) },
			domain.ProviderError{Kind: domain.UpstreamFailure}},
		"too large": {func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte(`{"x":"` + strings.Repeat("a", maxResponseBytes) + `"}`))
		}, domain.ProviderError{Kind: domain.UpstreamFailure}},
		"cut short": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.Write([]byte("{"))
		}, domain.ProviderError{Kind: domain.Unavailable, Retryable: true}},
		"connection dropped": {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
			domain.ProviderError{Kind: domain.Unavailable, Retryable: true}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := post(t, tc.handler)
			var pe *domain.ProviderError
			if !errors.As(err, &pe) || *pe != tc.want {
				t.Errorf("got %+v, want %+v", err, tc.want)
			}
		})
	}
}

func TestAbsentServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	_, err = NewClient(nil, "", nil).Post(t.Context(), "http://"+addr, struct{}{}, &struct{}{})
	var pe *domain.ProviderError
	if !errors.As(err, &pe) || pe.Kind != domain.Unavailable || !pe.Retryable {
		t.Fatalf("got %+v", err)
	}
}

// A deadline can also pass while the body is still arriving.
func TestDeadlineDuringBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("{"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := NewClient(nil, "", nil).Post(ctx, server.URL, struct{}{}, &struct{}{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}

func TestRequestID(t *testing.T) {
	for sent, want := range map[string]string{"req_1": "req_1", "a b": "", strings.Repeat("a", 129): ""} {
		id, err := post(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Key") != "secret" || r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("headers: %v", r.Header)
			}
			w.Header().Set("X-Request-Id", sent)
			w.Write([]byte("{}"))
		})
		if err != nil || id != want {
			t.Errorf("%q: got %q, %v", sent, id, err)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		ms, seconds string
		want        time.Duration
	}{
		{"", "", 0}, {"", "2", 2 * time.Second}, {"", "-2", 0}, {"", "soon", 0}, {"", "99999999999999", 0},
		{"1500", "9", 1500 * time.Millisecond}, {"bad", "9", 9 * time.Second},
		{"", now.Add(time.Minute).Format(http.TimeFormat), time.Minute},
		{"", now.Add(-time.Minute).Format(http.TimeFormat), 0},
	} {
		h := http.Header{}
		h.Set("Retry-After-Ms", tc.ms)
		h.Set("Retry-After", tc.seconds)
		if got := retryAfter(h, now); got != tc.want {
			t.Errorf("%q, %q: got %v, want %v", tc.ms, tc.seconds, got, tc.want)
		}
	}
}

func TestSplitSystem(t *testing.T) {
	message := func(role domain.Role, texts ...string) domain.Message {
		m := domain.Message{Role: role}
		for _, text := range texts {
			m.Content = append(m.Content, domain.ContentBlock{Type: "text", Text: text})
		}
		return m
	}
	user, late := message(domain.User, "u"), message(domain.System, "late")
	system, rest := SplitSystem([]domain.Message{message(domain.System, "a", " "), message(domain.Developer, "b"), user, late})
	if !reflect.DeepEqual(system, []string{"a", "b"}) || !reflect.DeepEqual(rest, []domain.Message{user, late}) {
		t.Errorf("got %v, %+v", system, rest)
	}
	if system, rest := SplitSystem([]domain.Message{late}); len(system) != 1 || len(rest) != 0 {
		t.Errorf("only instructions: %v, %v", system, rest)
	}
}
