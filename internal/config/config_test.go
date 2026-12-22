package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

func clearEnv(t *testing.T) {
	t.Helper()
	t.Setenv("SWITCHYARD_ADDR", "")
	t.Setenv("SWITCHYARD_LOG_LEVEL", "")
	t.Setenv("SWITCHYARD_SHUTDOWN_TIMEOUT", "")
}

func TestLoadDefaults(t *testing.T) {
	clearEnv(t)
	got, err := Load()
	want := Config{Addr: "127.0.0.1:8080", LogLevel: slog.LevelInfo, ShutdownTimeout: 10 * time.Second}
	if err != nil || got != want {
		t.Fatalf("Load() = %+v, %v; want %+v, nil", got, err, want)
	}
}

func TestLoadOverrides(t *testing.T) {
	t.Setenv("SWITCHYARD_ADDR", "[::1]:9000")
	t.Setenv("SWITCHYARD_LOG_LEVEL", "debug")
	t.Setenv("SWITCHYARD_SHUTDOWN_TIMEOUT", "250ms")
	got, err := Load()
	want := Config{Addr: "[::1]:9000", LogLevel: slog.LevelDebug, ShutdownTimeout: 250 * time.Millisecond}
	if err != nil || got != want {
		t.Fatalf("Load() = %+v, %v; want %+v, nil", got, err, want)
	}
}

func TestLoadInvalid(t *testing.T) {
	clearEnv(t)
	for key, values := range map[string][]string{
		"SWITCHYARD_ADDR":             {"localhost", ":http", ":65536"},
		"SWITCHYARD_LOG_LEVEL":        {"verbose"},
		"SWITCHYARD_SHUTDOWN_TIMEOUT": {"0", "-1s", "10"},
	} {
		for _, value := range values {
			t.Run(key+"="+value, func(t *testing.T) {
				t.Setenv(key, value)
				if _, err := Load(); err == nil || !strings.Contains(err.Error(), key) {
					t.Fatalf("want error naming %s, got %v", key, err)
				}
			})
		}
	}
}
