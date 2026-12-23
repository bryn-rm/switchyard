package config

import (
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Addr            string
	LogLevel        slog.Level
	RequestTimeout  time.Duration
	ShutdownTimeout time.Duration
	// APIKey authenticates /v1 callers. Empty disables authentication, which
	// Load allows only on a loopback address. Never log it.
	APIKey string
}

const minKeyLength = 32

func Load() (Config, error) {
	cfg := Config{
		Addr:            "127.0.0.1:8080",
		LogLevel:        slog.LevelInfo,
		RequestTimeout:  60 * time.Second,
		ShutdownTimeout: 10 * time.Second,
	}

	if addr := os.Getenv("SWITCHYARD_ADDR"); addr != "" {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return Config{}, fmt.Errorf("SWITCHYARD_ADDR must be host:port")
		}
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return Config{}, fmt.Errorf("SWITCHYARD_ADDR requires a numeric port from 0 to 65535")
		}
		cfg.Addr = addr
	}
	if level := os.Getenv("SWITCHYARD_LOG_LEVEL"); level != "" {
		if err := cfg.LogLevel.UnmarshalText([]byte(level)); err != nil {
			return Config{}, fmt.Errorf("invalid SWITCHYARD_LOG_LEVEL: %w", err)
		}
	}
	for name, target := range map[string]*time.Duration{
		"SWITCHYARD_REQUEST_TIMEOUT":  &cfg.RequestTimeout,
		"SWITCHYARD_SHUTDOWN_TIMEOUT": &cfg.ShutdownTimeout,
	} {
		if value := os.Getenv(name); value != "" {
			d, err := time.ParseDuration(value)
			if err != nil || d <= 0 {
				return Config{}, fmt.Errorf("%s must be a positive duration", name)
			}
			*target = d
		}
	}
	cfg.APIKey = os.Getenv("SWITCHYARD_API_KEY")
	if cfg.APIKey == "" {
		if !isLoopback(cfg.Addr) {
			return Config{}, fmt.Errorf("SWITCHYARD_API_KEY is required unless SWITCHYARD_ADDR is a loopback address")
		}
	} else if len(cfg.APIKey) < minKeyLength || strings.ContainsFunc(cfg.APIKey, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return Config{}, fmt.Errorf("SWITCHYARD_API_KEY must be at least %d printable ASCII characters without spaces", minKeyLength)
	}
	return cfg, nil
}

func isLoopback(addr string) bool {
	host, _, _ := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}
