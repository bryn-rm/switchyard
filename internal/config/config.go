package config

import (
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"time"
)

type Config struct {
	Addr            string
	LogLevel        slog.Level
	ShutdownTimeout time.Duration
}

func Load() (Config, error) {
	cfg := Config{
		Addr:            "127.0.0.1:8080",
		LogLevel:        slog.LevelInfo,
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
	if value := os.Getenv("SWITCHYARD_SHUTDOWN_TIMEOUT"); value != "" {
		d, err := time.ParseDuration(value)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("SWITCHYARD_SHUTDOWN_TIMEOUT must be a positive duration")
		}
		cfg.ShutdownTimeout = d
	}
	return cfg, nil
}
