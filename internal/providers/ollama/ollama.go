// Package ollama adapts a self-hosted Ollama server's native chat API.
package ollama

import (
	"context"
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
	"github.com/bryn-rm/switchyard/internal/providers/upstream"
)

const id = "ollama"

// Provider serves the models named by the operator. Startup never contacts the
// server, so it can be absent without affecting other providers.
type Provider struct {
	baseURL string
	models  []string
	context int
	local   bool
	client  *upstream.Client
}

// New takes the context window to request, since Ollama's own default depends
// on the machine and is often far below the model's limit.
func New(baseURL string, models []string, contextWindow int) *Provider {
	return &Provider{
		baseURL: strings.TrimRight(baseURL, "/"), models: models, context: contextWindow,
		local: isLoopback(baseURL), client: upstream.NewClient(nil, "", nil),
	}
}

func isLoopback(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return u.Hostname() == "localhost" || ip != nil && ip.IsLoopback()
}

func (*Provider) ID() string { return id }

func (p *Provider) Model(name string) (domain.Model, error) {
	if !slices.Contains(p.models, name) {
		return domain.Model{}, domain.ErrModelNotFound
	}
	m := domain.Model{
		ID: id + "/" + name, Provider: id, Upstream: name,
		Capabilities: domain.Capabilities{ContextWindow: p.context, MaxOutputTokens: p.context, Text: true, Temperature: true},
		Deployment:   domain.Local,
		DataPolicy:   domain.LocalOnly,
		Prices:       domain.Free,
	}
	if !p.local {
		m.Deployment, m.DataPolicy = domain.Remote, domain.OperatorHosted
	}
	return m, nil
}

func (*Provider) Stream(context.Context, domain.Request) (providers.Stream, error) {
	return nil, domain.ErrUnsupported
}

type message struct {
	Role    domain.Role `json:"role"`
	Content string      `json:"content"`
}

type request struct {
	Model    string    `json:"model"`
	Messages []message `json:"messages"`
	Stream   bool      `json:"stream"`
	Options  options   `json:"options"`
	// Both are always false. By default Ollama silently drops old messages
	// when the prompt is too long, or discards context while generating.
	Truncate bool `json:"truncate"`
	Shift    bool `json:"shift"`
}

type options struct {
	NumCtx      int      `json:"num_ctx"`
	NumPredict  *int     `json:"num_predict,omitempty"`
	Temperature *float64 `json:"temperature,omitempty"`
}

type response struct {
	Message *struct {
		Role      domain.Role `json:"role"`
		Content   string      `json:"content"`
		ToolCalls []any       `json:"tool_calls"`
	} `json:"message"`
	RemoteHost  string `json:"remote_host"`
	Done        bool   `json:"done"`
	DoneReason  string `json:"done_reason"`
	PromptEval  *int   `json:"prompt_eval_count"`
	CachedCount int    `json:"prompt_eval_cached_count"`
	Eval        int    `json:"eval_count"`
}

func (p *Provider) Complete(ctx context.Context, r domain.Request) (*domain.Response, error) {
	if _, err := providers.Check(ctx, p, r); err != nil {
		return nil, err
	}
	if err := p.checkModel(ctx, r.Model.Upstream); err != nil {
		return nil, err
	}
	body := request{
		Model: r.Model.Upstream, Messages: []message{},
		Options: options{NumCtx: p.context, NumPredict: r.MaxTokens, Temperature: r.Temperature},
	}
	for _, m := range r.Messages {
		role := m.Role
		if role == domain.Developer {
			role = domain.System
		}
		body.Messages = append(body.Messages, message{role, strings.Join(upstream.Texts(m), "\n")})
	}
	var resp response
	if _, err := p.client.Post(ctx, p.baseURL+"/api/chat", body, &resp); err != nil {
		return nil, err
	}
	return decode(r, resp)
}

// checkModel asks the server about the model before sending it any prompt. An
// Ollama server also forwards some models to a hosted service, and only its own
// metadata shows which. It also names what the model can do.
func (p *Provider) checkModel(ctx context.Context, name string) error {
	var info struct {
		RemoteHost   string   `json:"remote_host"`
		RemoteModel  string   `json:"remote_model"`
		Capabilities []string `json:"capabilities"`
	}
	if _, err := p.client.Post(ctx, p.baseURL+"/api/show", map[string]string{"model": name}, &info); err != nil {
		return err
	}
	if info.RemoteHost != "" || info.RemoteModel != "" {
		return domain.ErrModelNotFound
	}
	if !slices.Contains(info.Capabilities, "completion") {
		return domain.ErrUnsupported
	}
	return nil
}

func decode(r domain.Request, resp response) (*domain.Response, error) {
	m := resp.Message
	if m == nil || m.Role != domain.Assistant || len(m.ToolCalls) > 0 || !resp.Done || resp.RemoteHost != "" {
		return nil, upstream.Malformed("")
	}
	finish := domain.Unknown
	switch resp.DoneReason {
	case "stop":
		finish = domain.Stop
	case "length":
		finish = domain.Length
	}
	var usage domain.Usage
	if resp.PromptEval != nil {
		usage = domain.Usage{
			Input: *resp.PromptEval, Output: resp.Eval, Total: *resp.PromptEval + resp.Eval,
			CacheRead: resp.CachedCount, Source: domain.Reported,
		}
	}
	if usage.Validate() != nil {
		return nil, upstream.Malformed("")
	}
	// A reasoning model that runs out of tokens while thinking has no content.
	return upstream.Completion(r, []string{m.Content}, finish, usage, nil), nil
}
