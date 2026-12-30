// Package config reads the gateway's settings from the environment.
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
	// MaxAttempts limits the provider calls for one request.
	MaxAttempts int
	// AttemptTimeout bounds one call while a fallback model remains. Load
	// limits it to half of RequestTimeout.
	AttemptTimeout time.Duration
	// Fallbacks maps an alias to its models in order of preference.
	Fallbacks map[string][]string
	// APIKey authenticates /v1 callers. Empty disables authentication, which
	// Load allows only on a loopback address. Never log it.
	APIKey string

	// Projects replaces APIKey with project keys.
	Projects Projects

	// Each provider is enabled by its key, or for Ollama by naming models.
	// Never log the keys.
	OpenAIKey, AnthropicKey, GeminiKey string
	Ollama                             Ollama
}

// Projects configures shared use of the gateway. Load sets all fields or none.
// Never log any of them, since the URLs can contain passwords.
type Projects struct {
	DatabaseURL, RedisURL string
	AdminKey              string // Opens the management API.
}

func (p Projects) Enabled() bool { return p != Projects{} }

// Ollama configures an optional self-hosted server.
type Ollama struct {
	URL           string
	Models        []string // Empty disables Ollama.
	ContextWindow int
}

const (
	minKeyLength = 32
	maxAttempts  = 10
)

// Load applies the environment to the defaults and refuses invalid settings.
// Its errors never contain a key.
func Load() (Config, error) {
	cfg := Config{
		Addr:            "127.0.0.1:8080",
		LogLevel:        slog.LevelInfo,
		RequestTimeout:  60 * time.Second,
		ShutdownTimeout: 10 * time.Second,
		MaxAttempts:     3,
		AttemptTimeout:  30 * time.Second,
		Ollama:          Ollama{URL: "http://127.0.0.1:11434", ContextWindow: 4096},
	}
	// Later steps depend on what earlier ones have loaded.
	for _, load := range []func() error{
		cfg.loadServer, cfg.loadTimeouts, cfg.loadRecovery,
		cfg.Projects.load, cfg.loadAPIKey, cfg.loadProviderKeys, cfg.Ollama.load,
	} {
		if err := load(); err != nil {
			return Config{}, err
		}
	}
	return cfg, nil
}

func (c *Config) loadServer() error {
	if addr := os.Getenv("SWITCHYARD_ADDR"); addr != "" {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return fmt.Errorf("SWITCHYARD_ADDR must be host:port")
		}
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return fmt.Errorf("SWITCHYARD_ADDR requires a numeric port from 0 to 65535")
		}
		c.Addr = addr
	}
	if level := os.Getenv("SWITCHYARD_LOG_LEVEL"); level != "" {
		if err := c.LogLevel.UnmarshalText([]byte(level)); err != nil {
			return fmt.Errorf("invalid SWITCHYARD_LOG_LEVEL: %w", err)
		}
	}
	return nil
}

func (c *Config) loadTimeouts() error {
	for name, target := range map[string]*time.Duration{
		"SWITCHYARD_REQUEST_TIMEOUT":  &c.RequestTimeout,
		"SWITCHYARD_SHUTDOWN_TIMEOUT": &c.ShutdownTimeout,
		"SWITCHYARD_ATTEMPT_TIMEOUT":  &c.AttemptTimeout,
	} {
		if value := os.Getenv(name); value != "" {
			d, err := time.ParseDuration(value)
			if err != nil || d <= 0 {
				return fmt.Errorf("%s must be a positive duration", name)
			}
			*target = d
		}
	}
	// A longer one could never pass before the request's own deadline.
	c.AttemptTimeout = min(c.AttemptTimeout, c.RequestTimeout/2)
	return nil
}

func (c *Config) loadRecovery() error {
	if value := os.Getenv("SWITCHYARD_MAX_ATTEMPTS"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > maxAttempts {
			return fmt.Errorf("SWITCHYARD_MAX_ATTEMPTS must be from 1 to %d", maxAttempts)
		}
		c.MaxAttempts = n
	}
	var err error
	if c.Fallbacks, err = parseFallbacks(os.Getenv("SWITCHYARD_FALLBACKS")); err != nil {
		return err
	}
	for name, models := range c.Fallbacks {
		// One attempt turns recovery off, whatever the chains.
		if c.MaxAttempts > 1 && len(models) > c.MaxAttempts {
			return fmt.Errorf("SWITCHYARD_FALLBACKS gives %q %d models, but SWITCHYARD_MAX_ATTEMPTS allows only %d calls", name, len(models), c.MaxAttempts)
		}
	}
	return nil
}

func (c *Config) loadAPIKey() error {
	c.APIKey = os.Getenv("SWITCHYARD_API_KEY")
	switch {
	case c.Projects.Enabled():
		if c.APIKey == c.Projects.AdminKey {
			return fmt.Errorf("SWITCHYARD_ADMIN_KEY must differ from SWITCHYARD_API_KEY, which clients may still have")
		}
	case c.APIKey == "":
		if !isLoopback(c.Addr) {
			return fmt.Errorf("SWITCHYARD_API_KEY is required unless SWITCHYARD_ADDR is a loopback address")
		}
	case len(c.APIKey) < minKeyLength || !isToken(c.APIKey):
		return fmt.Errorf("SWITCHYARD_API_KEY must be at least %d printable ASCII characters without spaces", minKeyLength)
	}
	return nil
}

func (c *Config) loadProviderKeys() error {
	for _, p := range []struct {
		name   string
		target *string
	}{
		{"SWITCHYARD_OPENAI_API_KEY", &c.OpenAIKey},
		{"SWITCHYARD_ANTHROPIC_API_KEY", &c.AnthropicKey},
		{"SWITCHYARD_GEMINI_API_KEY", &c.GeminiKey},
	} {
		*p.target = os.Getenv(p.name)
		if !isToken(*p.target) {
			return fmt.Errorf("%s must be printable ASCII characters without spaces", p.name)
		}
		if *p.target != "" && c.APIKey == "" && !c.Projects.Enabled() {
			return fmt.Errorf("SWITCHYARD_API_KEY is required with %s, so that only authorized callers can spend from that account", p.name)
		}
	}
	return nil
}

// parseFallbacks reads chains such as "fast=a/x,b/y;smart=a/z". Whether the
// models exist is known only after the providers are registered.
func parseFallbacks(value string) (map[string][]string, error) {
	if value == "" {
		return nil, nil
	}
	chains := map[string][]string{}
	for chain := range strings.SplitSeq(value, ";") {
		name, models, _ := strings.Cut(chain, "=")
		name = strings.TrimSpace(name)
		if _, repeated := chains[name]; repeated {
			return nil, fmt.Errorf("SWITCHYARD_FALLBACKS defines %q twice", name)
		}
		for model := range strings.SplitSeq(models, ",") {
			model = strings.TrimSpace(model)
			if name == "" || !isToken(name) || model == "" || !isToken(model) {
				return nil, fmt.Errorf("SWITCHYARD_FALLBACKS must look like alias=provider/model,provider/model;alias=provider/model")
			}
			chains[name] = append(chains[name], model)
		}
	}
	return chains, nil
}

func (p *Projects) load() error {
	*p = Projects{DatabaseURL: os.Getenv("SWITCHYARD_DATABASE_URL"), RedisURL: os.Getenv("SWITCHYARD_REDIS_URL"), AdminKey: os.Getenv("SWITCHYARD_ADMIN_KEY")}
	if !p.Enabled() {
		return nil
	}
	if p.DatabaseURL == "" || p.RedisURL == "" || p.AdminKey == "" {
		return fmt.Errorf("project keys need all of SWITCHYARD_DATABASE_URL, SWITCHYARD_REDIS_URL and SWITCHYARD_ADMIN_KEY")
	}
	if len(p.AdminKey) < minKeyLength || !isToken(p.AdminKey) {
		return fmt.Errorf("SWITCHYARD_ADMIN_KEY must be at least %d printable ASCII characters without spaces", minKeyLength)
	}
	return nil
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
