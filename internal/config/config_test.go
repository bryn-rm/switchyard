package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

var testKey = strings.Repeat("k", minKeyLength)

func clearEnv(t *testing.T) {
	t.Helper()
	t.Setenv("SWITCHYARD_ADDR", "")
	t.Setenv("SWITCHYARD_LOG_LEVEL", "")
	t.Setenv("SWITCHYARD_REQUEST_TIMEOUT", "")
	t.Setenv("SWITCHYARD_SHUTDOWN_TIMEOUT", "")
	t.Setenv("SWITCHYARD_API_KEY", "")
}

func TestLoadDefaults(t *testing.T) {
	clearEnv(t)
	got, err := Load()
	want := Config{Addr: "127.0.0.1:8080", LogLevel: slog.LevelInfo, RequestTimeout: time.Minute, ShutdownTimeout: 10 * time.Second}
	if err != nil || got != want {
		t.Fatalf("Load() = %+v, %v; want %+v, nil", got, err, want)
	}
}

func TestLoadOverrides(t *testing.T) {
	t.Setenv("SWITCHYARD_ADDR", "0.0.0.0:9000")
	t.Setenv("SWITCHYARD_LOG_LEVEL", "debug")
	t.Setenv("SWITCHYARD_REQUEST_TIMEOUT", "5m")
	t.Setenv("SWITCHYARD_SHUTDOWN_TIMEOUT", "250ms")
	t.Setenv("SWITCHYARD_API_KEY", testKey)
	got, err := Load()
	want := Config{Addr: "0.0.0.0:9000", LogLevel: slog.LevelDebug, RequestTimeout: 5 * time.Minute, ShutdownTimeout: 250 * time.Millisecond, APIKey: testKey}
	if err != nil || got != want {
		t.Fatalf("Load() = %+v, %v; want %+v, nil", got, err, want)
	}
}

func TestLoadInvalid(t *testing.T) {
	clearEnv(t)
	for key, values := range map[string][]string{
		"SWITCHYARD_ADDR":             {"localhost", ":http", ":65536"},
		"SWITCHYARD_LOG_LEVEL":        {"verbose"},
		"SWITCHYARD_REQUEST_TIMEOUT":  {"0", "-1s", "10"},
		"SWITCHYARD_SHUTDOWN_TIMEOUT": {"0", "-1s", "10"},
		"SWITCHYARD_API_KEY":          {"short", testKey + " ", testKey + "\n", testKey + "é"},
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

func TestKeyRequiredOffLoopback(t *testing.T) {
	clearEnv(t)
	for addr, loopback := range map[string]bool{
		"127.0.0.1:0": true, "127.1.2.3:80": true, "[::1]:9000": true, "localhost:80": true,
		":8080": false, "0.0.0.0:80": false, "[::]:80": false, "192.168.1.5:80": false, "localhost.example.com:80": false,
	} {
		t.Setenv("SWITCHYARD_ADDR", addr)
		if _, err := Load(); (err == nil) != loopback {
			t.Errorf("%s without a key: %v", addr, err)
		}
	}
}

func TestKeyErrorHidesValue(t *testing.T) {
	clearEnv(t)
	t.Setenv("SWITCHYARD_API_KEY", "hunter2")
	if _, err := Load(); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatal(err)
	}
}
