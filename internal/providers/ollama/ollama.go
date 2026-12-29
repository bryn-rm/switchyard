// Package ollama adapts a self-hosted Ollama server's native chat API.
package ollama

import (
	"context"
	"crypto/rand"
	"encoding/json"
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
		// Not every model can use tools. That is checked for each request,
		// because only the server knows.
		Capabilities: domain.Capabilities{
			ContextWindow: p.context, MaxOutputTokens: p.context,
			Text: true, Temperature: true, Streaming: true, Tools: true,
		},
		Deployment: domain.Local,
		DataPolicy: domain.LocalOnly,
		Prices:     domain.Free,
	}
	if !p.local {
		m.Deployment, m.DataPolicy = domain.Remote, domain.OperatorHosted
	}
	return m, nil
}

type message struct {
	Role       domain.Role `json:"role"`
	Content    string      `json:"content"`
	Thinking   string      `json:"thinking,omitempty"`
	ToolCalls  []toolCall  `json:"tool_calls,omitempty"`
	ToolName   string      `json:"tool_name,omitempty"`
	ToolCallID string      `json:"tool_call_id,omitempty"`
}

type toolCall struct {
	ID       string `json:"id,omitempty"`
	Function struct {
		Index     int             `json:"index"`
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

type tool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type request struct {
	Model    string    `json:"model"`
	Messages []message `json:"messages"`
	Tools    []tool    `json:"tools,omitempty"`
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
	Message     *message `json:"message"`
	RemoteHost  string   `json:"remote_host"`
	Done        bool     `json:"done"`
	DoneReason  string   `json:"done_reason"`
	PromptEval  *int     `json:"prompt_eval_count"`
	CachedCount int      `json:"prompt_eval_cached_count"`
	Eval        int      `json:"eval_count"`
	Error       string   `json:"error"` // Only inside a stream.
}

func (p *Provider) Complete(ctx context.Context, r domain.Request) (*domain.Response, error) {
	body, err := p.prepare(ctx, r)
	if err != nil {
		return nil, err
	}
	var resp response
	if _, err := p.client.Post(ctx, p.baseURL+"/api/chat", body, &resp); err != nil {
		return nil, err
	}
	var a answer
	if _, err := a.add(resp); err != nil {
		return nil, err
	}
	if !resp.Done {
		return nil, upstream.Malformed("")
	}
	return a.response(r)
}

func (p *Provider) Stream(ctx context.Context, r domain.Request) (domain.Stream, error) {
	body, err := p.prepare(ctx, r)
	if err != nil {
		return nil, err
	}
	body.Stream = true
	s, err := p.client.Open(ctx, p.baseURL+"/api/chat", body, upstream.Lines)
	if err != nil {
		return nil, err
	}
	var a answer
	return s.Decode(func(data []byte) ([]domain.StreamEvent, error) {
		var resp response
		if a.held += len(data); a.held > upstream.MaxHeld || json.Unmarshal(data, &resp) != nil {
			return nil, upstream.Malformed("")
		}
		if resp.Error != "" {
			return nil, &domain.ProviderError{Kind: domain.Unavailable, Retryable: true}
		}
		events, err := a.add(resp)
		if err != nil || !resp.Done {
			return events, err
		}
		last, err := a.response(r)
		if err != nil {
			return nil, err
		}
		return append(events, upstream.Finished(last)...), nil
	}, nil), nil
}

func (p *Provider) prepare(ctx context.Context, r domain.Request) (request, error) {
	if _, err := providers.Check(ctx, p, r); err != nil {
		return request{}, err
	}
	body := request{
		Model: r.Model.Upstream, Messages: []message{},
		Options: options{NumCtx: p.context, NumPredict: r.MaxTokens, Temperature: r.Temperature},
	}
	// The API has no tool choice, but leaving the tools out has that effect.
	if r.ToolChoice.Mode != domain.ToolsNone {
		for _, t := range r.Tools {
			out := tool{Type: "function"}
			out.Function.Name, out.Function.Description, out.Function.Parameters = t.Name, t.Description, t.Schema()
			body.Tools = append(body.Tools, out)
		}
	}
	names := map[string]string{} // Results repeat the name of their function.
	needsTools := len(body.Tools) > 0
	for _, m := range r.Messages {
		out := message{Role: m.Role, Content: strings.Join(upstream.Texts(m), "\n")}
		if m.Role == domain.Developer {
			out.Role = domain.System
		}
		if m.Role == domain.Tool {
			out.ToolCallID, out.ToolName = m.ToolCallID, names[m.ToolCallID]
		}
		for i, c := range m.ToolCalls {
			args, err := upstream.Object(c.Arguments)
			if err != nil {
				return request{}, err
			}
			call := toolCall{ID: c.ID}
			call.Function.Index, call.Function.Name, call.Function.Arguments = i, c.Name, args
			out.ToolCalls = append(out.ToolCalls, call)
			names[c.ID] = c.Name
			needsTools = true
		}
		if m.ProviderData != nil {
			var own state
			if json.Unmarshal(m.ProviderData.Data, &own) != nil || own.Thinking == "" {
				return request{}, domain.ErrMessages
			}
			out.Thinking = own.Thinking
		}
		body.Messages = append(body.Messages, out)
	}
	return body, p.checkModel(ctx, r.Model.Upstream, needsTools)
}

// state is what Ollama asks to have back between a tool call and its result.
// The rest of the message has no signature or order to preserve.
type state struct {
	Thinking string `json:"thinking"`
}

// checkModel asks the server about the model before sending it any prompt. An
// Ollama server also forwards some models to a hosted service, and only its own
// metadata shows which. It also names what the model can do.
func (p *Provider) checkModel(ctx context.Context, name string, tools bool) error {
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
	if !slices.Contains(info.Capabilities, "completion") || tools && !slices.Contains(info.Capabilities, "tools") {
		return domain.ErrUnsupported
	}
	return nil
}

// answer collects one or more partial responses.
type answer struct {
	text, thinking strings.Builder
	calls          []domain.ToolCall
	last           response
	held           int
}

func (a *answer) add(resp response) ([]domain.StreamEvent, error) {
	m := resp.Message
	if m == nil || m.Role != domain.Assistant || resp.RemoteHost != "" {
		return nil, upstream.Malformed("")
	}
	a.last = resp
	a.text.WriteString(m.Content)
	a.thinking.WriteString(m.Thinking)
	events := upstream.TextEvent(m.Content)
	for _, c := range m.ToolCalls {
		args, err := upstream.Object(string(c.Function.Arguments))
		if err != nil || c.Function.Name == "" {
			return nil, upstream.Malformed("")
		}
		if c.ID == "" {
			c.ID = "call_" + rand.Text()
		}
		events = append(events, upstream.CallEvent(domain.ToolCallDelta{Index: len(a.calls), ID: c.ID, Name: c.Function.Name, Arguments: string(args)})...)
		a.calls = append(a.calls, domain.ToolCall{ID: c.ID, Name: c.Function.Name, Arguments: string(args)})
	}
	return events, nil
}

func (a *answer) response(r domain.Request) (*domain.Response, error) {
	finish := domain.Unknown
	switch a.last.DoneReason {
	case "stop":
		finish = domain.Stop
	case "length":
		finish = domain.Length
	}
	var usage domain.Usage
	if in := a.last.PromptEval; in != nil {
		usage = domain.Usage{
			Input: *in, Output: a.last.Eval, Total: *in + a.last.Eval,
			CacheRead: a.last.CachedCount, Source: domain.Reported,
		}
	}
	if usage.Validate() != nil {
		return nil, upstream.Malformed("")
	}
	var data json.RawMessage
	if len(a.calls) > 0 && a.thinking.Len() > 0 {
		data, _ = json.Marshal(state{a.thinking.String()})
	}
	// A reasoning model that runs out of tokens while thinking has no content.
	var texts []string
	if a.text.Len() > 0 {
		texts = []string{a.text.String()}
	}
	return upstream.Completion(r, texts, a.calls, finish, usage, data), nil
}
