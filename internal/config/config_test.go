package config

import (
	"log/slog"
	"reflect"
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
	t.Setenv("SWITCHYARD_MAX_ATTEMPTS", "")
	t.Setenv("SWITCHYARD_ATTEMPT_TIMEOUT", "")
	t.Setenv("SWITCHYARD_FALLBACKS", "")
	for _, name := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "OLLAMA_URL", "OLLAMA_MODELS", "OLLAMA_CONTEXT_WINDOW", "DATABASE_URL", "REDIS_URL", "ADMIN_KEY"} {
		t.Setenv("SWITCHYARD_"+name, "")
	}
}

func TestLoadDefaults(t *testing.T) {
	clearEnv(t)
	got, err := Load()
	want := Config{Addr: "127.0.0.1:8080", LogLevel: slog.LevelInfo, RequestTimeout: time.Minute, ShutdownTimeout: 10 * time.Second,
		MaxAttempts: 3, AttemptTimeout: 30 * time.Second,
		Ollama: Ollama{URL: "http://127.0.0.1:11434", ContextWindow: 4096}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Load() = %+v, %v; want %+v, nil", got, err, want)
	}
}

func TestLoadOverrides(t *testing.T) {
	clearEnv(t)
	t.Setenv("SWITCHYARD_OPENAI_API_KEY", "openai-test")
	t.Setenv("SWITCHYARD_ANTHROPIC_API_KEY", "anthropic-test")
	t.Setenv("SWITCHYARD_GEMINI_API_KEY", "gemini-test")
	t.Setenv("SWITCHYARD_OLLAMA_URL", "https://ollama.internal:8443")
	t.Setenv("SWITCHYARD_OLLAMA_MODELS", "qwen3:0.6b, llama3.2")
	t.Setenv("SWITCHYARD_OLLAMA_CONTEXT_WINDOW", "8192")
	t.Setenv("SWITCHYARD_ADDR", "0.0.0.0:9000")
	t.Setenv("SWITCHYARD_LOG_LEVEL", "debug")
	t.Setenv("SWITCHYARD_REQUEST_TIMEOUT", "5m")
	t.Setenv("SWITCHYARD_SHUTDOWN_TIMEOUT", "250ms")
	t.Setenv("SWITCHYARD_API_KEY", testKey)
	t.Setenv("SWITCHYARD_MAX_ATTEMPTS", "10")
	t.Setenv("SWITCHYARD_ATTEMPT_TIMEOUT", "5s")
	t.Setenv("SWITCHYARD_FALLBACKS", "fast=a/x:1, b/y; one=a/x")
	got, err := Load()
	want := Config{Addr: "0.0.0.0:9000", LogLevel: slog.LevelDebug, RequestTimeout: 5 * time.Minute, ShutdownTimeout: 250 * time.Millisecond, APIKey: testKey,
		MaxAttempts: 10, AttemptTimeout: 5 * time.Second, Fallbacks: map[string][]string{"fast": {"a/x:1", "b/y"}, "one": {"a/x"}},
		OpenAIKey: "openai-test", AnthropicKey: "anthropic-test", GeminiKey: "gemini-test",
		Ollama: Ollama{URL: "https://ollama.internal:8443", Models: []string{"qwen3:0.6b", "llama3.2"}, ContextWindow: 8192}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Load() = %+v, %v; want %+v, nil", got, err, want)
	}
}

func TestLoadInvalid(t *testing.T) {
	clearEnv(t)
	for key, values := range map[string][]string{
		"SWITCHYARD_ADDR":                  {"localhost", ":http", ":65536"},
		"SWITCHYARD_LOG_LEVEL":             {"verbose"},
		"SWITCHYARD_REQUEST_TIMEOUT":       {"0", "-1s", "10"},
		"SWITCHYARD_SHUTDOWN_TIMEOUT":      {"0", "-1s", "10"},
		"SWITCHYARD_ATTEMPT_TIMEOUT":       {"0", "10"},
		"SWITCHYARD_MAX_ATTEMPTS":          {"0", "-1", "11", "many"},
		"SWITCHYARD_FALLBACKS":             {"a", "=a/x", "a=", "a=b/x,", "a=b/x;", "a b=c/x", "a=b x", "a=b/x;a=c/y", "a=b/1,b/2,b/3,b/4"},
		"SWITCHYARD_API_KEY":               {"short", testKey + " ", testKey + "\n", testKey + "é"},
		"SWITCHYARD_OPENAI_API_KEY":        {"a b", "a\n"},
		"SWITCHYARD_ANTHROPIC_API_KEY":     {"a b"},
		"SWITCHYARD_GEMINI_API_KEY":        {"a b"},
		"SWITCHYARD_OLLAMA_MODELS":         {",", "a,,b", "a b", "gpt-oss:cloud", "gpt-oss:120b-cloud"},
		"SWITCHYARD_OLLAMA_URL":            {"127.0.0.1:11434", "ftp://host", "http://", "http://user:pw@host", "http://host?a=b", "http://host"},
		"SWITCHYARD_OLLAMA_CONTEXT_WINDOW": {"0", "-1", "4k"},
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

func TestProviderKeysNeedGatewayKey(t *testing.T) {
	for _, name := range []string{"SWITCHYARD_OPENAI_API_KEY", "SWITCHYARD_ANTHROPIC_API_KEY", "SWITCHYARD_GEMINI_API_KEY"} {
		clearEnv(t)
		t.Setenv(name, "sk-hunter2")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s without a gateway key: %v", name, err)
		}
		t.Setenv("SWITCHYARD_API_KEY", testKey)
		if _, err := Load(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	clearEnv(t)
	t.Setenv("SWITCHYARD_OLLAMA_MODELS", "qwen3:0.6b")
	if _, err := Load(); err != nil {
		t.Errorf("Ollama alone: %v", err)
	}
}

func TestRecoverySettings(t *testing.T) {
	clearEnv(t)
	t.Setenv("SWITCHYARD_REQUEST_TIMEOUT", "20s")
	t.Setenv("SWITCHYARD_FALLBACKS", "a=b/1,b/2,b/3,b/4")
	t.Setenv("SWITCHYARD_MAX_ATTEMPTS", "4")
	if cfg, err := Load(); err != nil || cfg.AttemptTimeout != 10*time.Second {
		t.Errorf("attempt timeout %v, %v", cfg.AttemptTimeout, err)
	}
	t.Setenv("SWITCHYARD_MAX_ATTEMPTS", "1") // Turns recovery off.
	if _, err := Load(); err != nil {
		t.Error(err)
	}
}

func TestProjects(t *testing.T) {
	names := []string{"SWITCHYARD_DATABASE_URL", "SWITCHYARD_REDIS_URL", "SWITCHYARD_ADMIN_KEY"}
	admin := strings.Repeat("a", minKeyLength)
	full := func(t *testing.T) {
		clearEnv(t)
		t.Setenv(names[0], "postgres://u:hunter2@db/x")
		t.Setenv(names[1], "redis://:hunter2@redis")
		t.Setenv(names[2], admin)
	}
	full(t)
	// Project keys take the place of the gateway key everywhere.
	t.Setenv("SWITCHYARD_ADDR", ":8080")
	t.Setenv("SWITCHYARD_OPENAI_API_KEY", "openai-test")
	cfg, err := Load()
	want := Projects{DatabaseURL: "postgres://u:hunter2@db/x", RedisURL: "redis://:hunter2@redis", AdminKey: admin}
	if err != nil || cfg.Projects != want || !cfg.Projects.Enabled() {
		t.Errorf("got %+v, %v", cfg.Projects, err)
	}
	for _, name := range names {
		full(t)
		t.Setenv(name, "")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("without %s: %v", name, err)
		}
	}
	for _, key := range []string{"short", admin + " "} {
		full(t)
		t.Setenv(names[2], key)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), names[2]) || strings.Contains(err.Error(), key) {
			t.Errorf("admin key %q: %v", key, err)
		}
	}
	full(t)
	t.Setenv("SWITCHYARD_API_KEY", admin)
	if _, err := Load(); err == nil {
		t.Error("the old shared key became the admin key")
	}
}
