// Command gateway serves the Switchyard API. "gateway migrate" prepares its
// database instead.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/bryn-rm/switchyard/internal/admission"
	"github.com/bryn-rm/switchyard/internal/api"
	"github.com/bryn-rm/switchyard/internal/config"
	"github.com/bryn-rm/switchyard/internal/execution"
	"github.com/bryn-rm/switchyard/internal/providers"
	"github.com/bryn-rm/switchyard/internal/providers/anthropic"
	"github.com/bryn-rm/switchyard/internal/providers/gemini"
	"github.com/bryn-rm/switchyard/internal/providers/mock"
	"github.com/bryn-rm/switchyard/internal/providers/ollama"
	"github.com/bryn-rm/switchyard/internal/providers/openai"
	"github.com/bryn-rm/switchyard/internal/registry"
	"github.com/bryn-rm/switchyard/internal/storage/postgres"
)

func main() {
	if len(os.Args) > 1 {
		command(os.Args[1:])
		return
	}
	cfg, err := config.Load()
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	if err != nil {
		logger.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Restore default handling so a second signal ends the drain immediately.
	context.AfterFunc(ctx, stop)
	if err := run(ctx, cfg, logger); err != nil {
		logger.Error("gateway failed", "error", err)
		os.Exit(1)
	}
}

// command runs "migrate", which needs only the database URL.
func command(args []string) {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if len(args) != 1 || args[0] != "migrate" {
		logger.Error("unknown command, expected migrate or nothing")
		os.Exit(2)
	}
	url := os.Getenv("SWITCHYARD_DATABASE_URL")
	if url == "" {
		logger.Error("SWITCHYARD_DATABASE_URL is required")
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := postgres.Migrate(ctx, url, logger); err != nil {
		logger.Error("migration failed", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	models, err := register(cfg)
	if err != nil {
		return err
	}
	executor := execution.New(models, logger, execution.Options{MaxAttempts: cfg.MaxAttempts, AttemptTimeout: cfg.AttemptTimeout})
	options := api.Options{
		Ready:          func() bool { return ctx.Err() == nil },
		Completer:      executor,
		Models:         models.Models,
		Logger:         logger,
		APIKey:         cfg.APIKey,
		RequestTimeout: cfg.RequestTimeout,
	}
	finish := func() {}
	if p := cfg.Projects; p.Enabled() {
		// Neither connects yet. Requests are refused until both answer.
		store, err := postgres.Open(p.DatabaseURL)
		if err != nil {
			return fmt.Errorf("SWITCHYARD_DATABASE_URL: %w", err)
		}
		defer store.Close()
		limiter, err := admission.OpenLimiter(p.RedisURL)
		if err != nil {
			return fmt.Errorf("SWITCHYARD_REDIS_URL: %w", err)
		}
		defer limiter.Close()
		gate := admission.New(executor, limiter, store, logger, cfg.RequestTimeout)
		options.Completer, options.Projects, options.AdminKey = gate, store, p.AdminKey
		finish = gate.Close
	}
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	srv := &http.Server{
		Handler: api.NewHandler(options),
		// Defaults for the probes. Chat completions set their own deadlines.
		ReadTimeout:       10 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}
	logger.Info("gateway listening", "addr", ln.Addr().String())
	switch {
	case cfg.Projects.Enabled() && cfg.APIKey != "":
		logger.Warn("SWITCHYARD_API_KEY is ignored, since project keys are enabled")
	case !cfg.Projects.Enabled() && cfg.APIKey == "":
		logger.Warn("authentication disabled, set SWITCHYARD_API_KEY to require a key")
	}
	err = serve(ctx, srv, ln, cfg.ShutdownTimeout, logger)
	finish() // Requests that a forced shutdown cut off still settle.
	return err
}

// register lists the configured providers' models without contacting any
// provider, so one that is down or absent cannot stop the gateway.
func register(cfg config.Config) (*registry.Registry, error) {
	models := registry.New()
	simulated := mock.Provider{Latency: 10 * time.Millisecond}
	type source struct {
		provider providers.Provider
		models   []string
	}
	sources := []source{
		{simulated, append(mock.FailureModels(), "chat")},
		{ollama.New(cfg.Ollama.URL, cfg.Ollama.Models, cfg.Ollama.ContextWindow), cfg.Ollama.Models},
	}
	if cfg.OpenAIKey != "" {
		sources = append(sources, source{openai.New(openai.BaseURL, cfg.OpenAIKey), openai.Models()})
	}
	if cfg.AnthropicKey != "" {
		sources = append(sources, source{anthropic.New(anthropic.BaseURL, cfg.AnthropicKey), anthropic.Models()})
	}
	if cfg.GeminiKey != "" {
		sources = append(sources, source{gemini.New(gemini.BaseURL, cfg.GeminiKey), gemini.Models()})
	}
	for _, s := range sources {
		for _, model := range s.models {
			if err := models.Register(s.provider, model); err != nil {
				return nil, err
			}
		}
	}
	chains := map[string][]string{"switchyard/auto": {"mock/chat"}}
	maps.Copy(chains, cfg.Fallbacks)
	for _, name := range slices.Sorted(maps.Keys(chains)) {
		if err := models.Alias(name, chains[name]...); err != nil {
			return nil, err
		}
	}
	return models, nil
}

func serve(ctx context.Context, srv *http.Server, ln net.Listener, timeout time.Duration, logger *slog.Logger) error {
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		logger.Info("gateway shutting down", "timeout", timeout.String())
	}

	// Give active requests their own drain window after the signal.
	drain, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := srv.Shutdown(drain); err != nil {
		srv.Close()
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-done; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
