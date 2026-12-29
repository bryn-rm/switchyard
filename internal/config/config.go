package config

import (
	"fmt"
	"log/slog"
	"net"
	"net/url"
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

	// Each provider is enabled by its key, or for Ollama by naming models.
	// Never log the keys.
	OpenAIKey, AnthropicKey, GeminiKey string
	Ollama                             Ollama
}

// Ollama configures an optional self-hosted server.
type Ollama struct {
	URL           string
	Models        []string // Empty disables Ollama.
	ContextWindow int
}

const minKeyLength = 32

func Load() (Config, error) {
	cfg := Config{
		Addr:            "127.0.0.1:8080",
		LogLevel:        slog.LevelInfo,
		RequestTimeout:  60 * time.Second,
		ShutdownTimeout: 10 * time.Second,
		Ollama:          Ollama{URL: "http://127.0.0.1:11434", ContextWindow: 4096},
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
	} else if len(cfg.APIKey) < minKeyLength || !isToken(cfg.APIKey) {
		return Config{}, fmt.Errorf("SWITCHYARD_API_KEY must be at least %d printable ASCII characters without spaces", minKeyLength)
	}
	for _, p := range []struct {
		name   string
		target *string
	}{
		{"SWITCHYARD_OPENAI_API_KEY", &cfg.OpenAIKey},
		{"SWITCHYARD_ANTHROPIC_API_KEY", &cfg.AnthropicKey},
		{"SWITCHYARD_GEMINI_API_KEY", &cfg.GeminiKey},
	} {
		*p.target = os.Getenv(p.name)
		if !isToken(*p.target) {
			return Config{}, fmt.Errorf("%s must be printable ASCII characters without spaces", p.name)
		}
		if *p.target != "" && cfg.APIKey == "" {
			return Config{}, fmt.Errorf("SWITCHYARD_API_KEY is required with %s, so that only authorized callers can spend from that account", p.name)
		}
	}
	if err := cfg.Ollama.load(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (o *Ollama) load() error {
	if models := os.Getenv("SWITCHYARD_OLLAMA_MODELS"); models != "" {
		for name := range strings.SplitSeq(models, ",") {
			name = strings.TrimSpace(name)
			if name == "" || !isToken(name) {
				return fmt.Errorf("SWITCHYARD_OLLAMA_MODELS must be comma-separated model names")
			}
			// Ollama forwards these to its hosted service.
			if _, tag, _ := strings.Cut(name, ":"); tag == "cloud" || strings.HasSuffix(tag, "-cloud") {
				return fmt.Errorf("SWITCHYARD_OLLAMA_MODELS must not name Ollama cloud models")
			}
			o.Models = append(o.Models, name)
		}
	}
	if value := os.Getenv("SWITCHYARD_OLLAMA_URL"); value != "" {
		u, err := url.Parse(value)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("SWITCHYARD_OLLAMA_URL must be an http or https URL without credentials or a query")
		}
		if len(o.Models) == 0 {
			return fmt.Errorf("SWITCHYARD_OLLAMA_MODELS is required with SWITCHYARD_OLLAMA_URL")
		}
		o.URL = value
	}
	if value := os.Getenv("SWITCHYARD_OLLAMA_CONTEXT_WINDOW"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			return fmt.Errorf("SWITCHYARD_OLLAMA_CONTEXT_WINDOW must be a positive number of tokens")
		}
		o.ContextWindow = n
	}
	return nil
}

func isToken(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r > '~' })
}

func isLoopback(addr string) bool {
	host, _, _ := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}
