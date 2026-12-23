package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/bryn-rm/switchyard/internal/api"
	"github.com/bryn-rm/switchyard/internal/config"
	"github.com/bryn-rm/switchyard/internal/execution"
	"github.com/bryn-rm/switchyard/internal/providers/mock"
	"github.com/bryn-rm/switchyard/internal/registry"
)

func main() {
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

func run(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	models := registry.New()
	provider := mock.Provider{Latency: 10 * time.Millisecond}
	if err := models.Register(provider, "chat", true, "switchyard/auto"); err != nil {
		return err
	}
	for _, model := range mock.FailureModels() {
		if err := models.Register(provider, model, true); err != nil {
			return err
		}
	}
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	srv := &http.Server{
		Handler: api.NewHandler(api.Options{
			Ready:          func() bool { return ctx.Err() == nil },
			Completer:      execution.New(models, logger),
			Models:         models.Models,
			Logger:         logger,
			APIKey:         cfg.APIKey,
			RequestTimeout: cfg.RequestTimeout,
		}),
		// Defaults for the probes. Chat completions set their own deadlines.
		ReadTimeout:       10 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}
	logger.Info("gateway listening", "addr", ln.Addr().String())
	if cfg.APIKey == "" {
		logger.Warn("authentication disabled, set SWITCHYARD_API_KEY to require a key")
	}
	return serve(ctx, srv, ln, cfg.ShutdownTimeout, logger)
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
