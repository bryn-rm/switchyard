package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/bryn-rm/switchyard/internal/config"
)

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func TestRunListenError(t *testing.T) {
	cfg := config.Config{Addr: listen(t).Addr().String()}
	if err := run(t.Context(), cfg, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("expected bind error")
	}
}

func TestShutdown(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		wantErr error
	}{
		{"drain", 3 * time.Second, nil},
		{"force close", 50 * time.Millisecond, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln := listen(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			draining := make(chan struct{})
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				cancel() // Trigger shutdown with this request in flight.
				<-draining
				if tc.wantErr != nil {
					<-r.Context().Done()
					return
				}
				w.Write([]byte("complete"))
			})}
			srv.RegisterOnShutdown(func() { close(draining) })
			defer srv.Close()
			done := make(chan error, 1)
			go func() {
				done <- serve(ctx, srv, ln, tc.timeout, slog.New(slog.DiscardHandler))
			}()

			client := http.Client{Timeout: 5 * time.Second}
			resp, err := client.Get("http://" + ln.Addr().String())
			if err == nil {
				defer resp.Body.Close()
				body, readErr := io.ReadAll(resp.Body)
				if tc.wantErr != nil || readErr != nil || string(body) != "complete" {
					t.Fatalf("unexpected response: %q, %v", body, readErr)
				}
			} else if tc.wantErr == nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("serve returned %v, want %v", err, tc.wantErr)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("server did not stop")
			}
		})
	}
}
