package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bryn-rm/switchyard/internal/config"
	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/execution"
)

// TestMain lets a test run the real process by executing this binary again.
func TestMain(m *testing.M) {
	if os.Getenv("SWITCHYARD_TEST_PROCESS") != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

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

func TestSecondSignalEndsDrain(t *testing.T) {
	cmd := exec.Command(os.Args[0])
	// Settings and provider keys from the developer's shell must not reach it.
	env := slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "SWITCHYARD_") })
	cmd.Env = append(env, "SWITCHYARD_TEST_PROCESS=1", "SWITCHYARD_ADDR=127.0.0.1:0", "SWITCHYARD_SHUTDOWN_TIMEOUT=1m")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()

	lines := bufio.NewScanner(stderr)
	waitFor := func(message string) map[string]any {
		for lines.Scan() {
			var line map[string]any
			if json.Unmarshal(lines.Bytes(), &line) == nil && line["msg"] == message {
				return line
			}
		}
		t.Fatalf("no %q log line", message)
		return nil
	}
	conn, err := net.Dial("tcp", waitFor("gateway listening")["addr"].(string))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// An unfinished request keeps the drain waiting. The server answers 100
	// Continue once the handler starts reading the body.
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: test\r\nContent-Type: application/json\r\nContent-Length: 9\r\nExpect: 100-continue\r\n\r\n")
	if line, err := bufio.NewReader(conn).ReadString('\n'); err != nil || line != "HTTP/1.1 100 Continue\r\n" {
		t.Fatalf("got %q, %v", line, err)
	}

	cmd.Process.Signal(syscall.SIGTERM)
	waitFor("gateway shutting down")
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timeout := time.After(5 * time.Second)
	for {
		// Default handling returns just after the log line, so keep signalling.
		cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
			if status := cmd.ProcessState.Sys().(syscall.WaitStatus); status.Signal() != syscall.SIGTERM {
				t.Fatalf("exit: %v", cmd.ProcessState)
			}
			return
		case <-timeout:
			t.Fatal("second signal ignored")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func TestRegister(t *testing.T) {
	// Nothing listens on this port, as when Ollama is not installed.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	cfg := config.Config{Ollama: config.Ollama{URL: "http://" + ln.Addr().String(), Models: []string{"qwen3:0.6b"}, ContextWindow: 4096}}
	models, err := register(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for name, m := range models.Models() {
		if m.DataPolicy != domain.LocalOnly {
			t.Errorf("%s is served without a provider key", name)
		}
	}
	run := execution.New(models, slog.New(slog.DiscardHandler), execution.Options{MaxAttempts: 1})
	complete := func(model string) error {
		_, err := run.Complete(t.Context(), domain.Request{RequestedModel: model,
			Messages: []domain.Message{{Role: domain.User, Content: []domain.ContentBlock{{Type: "text", Text: "Hello"}}}}})
		return err
	}
	var pe *domain.ProviderError
	if err := complete("ollama/qwen3:0.6b"); !errors.As(err, &pe) || pe.Kind != domain.Unavailable {
		t.Errorf("absent Ollama: %v", err)
	}
	if err := complete("mock/chat"); err != nil {
		t.Errorf("another provider while Ollama is absent: %v", err)
	}

	cfg.Fallbacks = map[string][]string{"fast": {"openai/gpt-6-luna", "mock/chat"}}
	if _, err := register(cfg); err == nil || !strings.Contains(err.Error(), "gpt-6-luna") {
		t.Errorf("fallback without its provider: %v", err)
	}
	cfg.Fallbacks["switchyard/auto"] = []string{"openai/gpt-6-luna", "anthropic/claude-haiku-5-5"}

	cfg.OpenAIKey, cfg.AnthropicKey, cfg.GeminiKey = "a", "b", "c"
	if models, err = register(cfg); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"openai/gpt-6-luna", "anthropic/claude-haiku-5-5", "gemini/gemini-helium", "ollama/qwen3:0.6b", "mock/chat", "fast"} {
		if _, err := models.Resolve(name); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if chain, err := models.Resolve("switchyard/auto"); err != nil || len(chain) != 2 {
		t.Errorf("redefined default alias: %+v, %v", chain, err)
	}
	cfg.Fallbacks = map[string][]string{"private": {"ollama/qwen3:0.6b", "openai/gpt-6-luna"}}
	if _, err := register(cfg); err == nil {
		t.Error("local alias falls back to a hosted model")
	}
}
