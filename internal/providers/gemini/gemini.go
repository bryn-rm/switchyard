// Package gemini adapts the Gemini API's generateContent method.
package gemini

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
	"github.com/bryn-rm/switchyard/internal/providers/upstream"
)

const (
	id = "gemini"
	// BaseURL is the public endpoint.
	BaseURL = "https://generativelanguage.googleapis.com"
)

// implemented lists what this adapter can translate so far.
var implemented = domain.Capabilities{Text: true, Streaming: true, Tools: true, ForcedTools: true}

// placeholderSignature is Google's documented stand-in for a function call
// whose signature is missing, because another model made the call or the client
// dropped the provider data. Without any signature the API rejects the history.
const placeholderSignature = "skip_thought_signature_validator"

type Provider struct {
	baseURL string
	client  *upstream.Client
}

// New sends the key in a header. The query parameter would put it in URLs.
func New(baseURL, apiKey string) *Provider {
	header := http.Header{"X-Goog-Api-Key": {apiKey}}
	return &Provider{baseURL, upstream.NewClient(header, "", classify)}
}

func (*Provider) ID() string { return id }

type request struct {
	SystemInstruction *content         `json:"systemInstruction,omitempty"`
	Contents          []any            `json:"contents"`
	GenerationConfig  generationConfig `json:"generationConfig"`
	Store             bool             `json:"store"` // Always false, overriding the project's request logging.
	Tools             []tools          `json:"tools,omitempty"`
	ToolConfig        *toolConfig      `json:"toolConfig,omitempty"`
}

type tools struct {
	Declarations []declaration `json:"functionDeclarations"`
}

type declaration struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parametersJsonSchema"`
}

type toolConfig struct {
	Calling struct {
		Mode    string   `json:"mode"`
		Allowed []string `json:"allowedFunctionNames,omitempty"`
	} `json:"functionCallingConfig"`
}

type functionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

type functionResponse struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Response map[string]string `json:"response"`
}

type generationConfig struct {
	MaxOutputTokens *int `json:"maxOutputTokens,omitempty"`
}

type content struct {
	Role  string `json:"role,omitempty"`
	Parts []part `json:"parts"`
}

type part struct {
	Text      string            `json:"text,omitempty"`
	Call      *functionCall     `json:"functionCall,omitempty"`
	Result    *functionResponse `json:"functionResponse,omitempty"`
	Signature string            `json:"thoughtSignature,omitempty"`
}

type responsePart struct {
	Text             *string       `json:"text"`
	Thought          bool          `json:"thought"`
	ThoughtSignature string        `json:"thoughtSignature"`
	Call             *functionCall `json:"functionCall"`
}

type response struct {
	Candidates []struct {
		Content      json.RawMessage `json:"content"`
		FinishReason string          `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	Usage      *usageCounts `json:"usageMetadata"`
	ResponseID string       `json:"responseId"`
	Error      *struct {
		Code int `json:"code"`
	} `json:"error"` // Only inside a stream.
}

type usageCounts struct {
	Prompt     int `json:"promptTokenCount"` // Includes the cached part.
	Candidates int `json:"candidatesTokenCount"`
	Thoughts   int `json:"thoughtsTokenCount"`
	Total      int `json:"totalTokenCount"`
	Cached     int `json:"cachedContentTokenCount"`
}

func (u *usageCounts) canonical() domain.Usage {
	return domain.Usage{
		Input: u.Prompt, Output: u.Candidates + u.Thoughts, Total: u.Total,
		CacheRead: u.Cached, Source: domain.Reported,
	}
}

func (p *Provider) Complete(ctx context.Context, r domain.Request) (*domain.Response, error) {
	body, err := p.encode(ctx, r)
	if err != nil {
		return nil, err
	}
	var resp response
	if _, err := p.client.Post(ctx, p.url(r)+":generateContent", body, &resp); err != nil {
		return nil, err
	}
	var a answer
	events, err := a.add(resp)
	if err != nil {
		return nil, err
	}
	var texts []string
	var calls []domain.ToolCall
	for _, e := range events {
		if t := e.ToolCall; t != nil {
			calls = append(calls, domain.ToolCall{ID: t.ID, Name: t.Name, Arguments: t.Arguments})
		} else {
			texts = append(texts, e.Text)
		}
	}
	finish, state, err := a.finish()
	if err != nil {
		return nil, err
	}
	return upstream.Completion(r, texts, calls, finish, a.usage, state), nil
}

func (p *Provider) Stream(ctx context.Context, r domain.Request) (domain.Stream, error) {
	body, err := p.encode(ctx, r)
	if err != nil {
		return nil, err
	}
	s, err := p.client.Open(ctx, p.url(r)+":streamGenerateContent?alt=sse", body, upstream.SSE)
	if err != nil {
		return nil, err
	}
	// Every event is a partial response. None marks the end, so the answer
	// ends with the HTTP response once a finish reason has arrived.
	var a answer
	next := func(data []byte) ([]domain.StreamEvent, error) {
		var resp response
		if a.held += len(data); a.held > upstream.MaxHeld || json.Unmarshal(data, &resp) != nil {
			return nil, upstream.Malformed("")
		}
		if resp.Error != nil {
			return nil, failure(resp.Error.Code)
		}
		return a.add(resp)
	}
	end := func() ([]domain.StreamEvent, error) {
		if a.reason == "" {
			return nil, nil
		}
		finish, state, err := a.finish()
		if err != nil {
			return nil, err
		}
		if finish == domain.Stop && a.calls > 0 {
			finish = domain.ToolCalls
		}
		last := &domain.Finish{Reason: finish, Usage: a.usage}
		if state != nil {
			last.ProviderData = &domain.ProviderData{Provider: id, Data: state}
		}
		return []domain.StreamEvent{{Finish: last}}, nil
	}
	return s.Decode(next, end), nil
}

func (p *Provider) url(r domain.Request) string {
	return p.baseURL + "/v1beta/models/" + r.Model.Upstream
}

func (p *Provider) encode(ctx context.Context, r domain.Request) (request, error) {
	if _, err := providers.Check(ctx, p, r); err != nil {
		return request{}, err
	}
	system, rest := upstream.SplitSystem(r.Messages)
	contents, err := encodeMessages(rest)
	if err != nil {
		return request{}, err
	}
	body := request{Contents: contents, GenerationConfig: generationConfig{r.MaxTokens}}
	if len(system) > 0 {
		body.SystemInstruction = &content{Parts: parts(system)}
	}
	if len(r.Tools) > 0 {
		var all tools
		for _, t := range r.Tools {
			all.Declarations = append(all.Declarations, declaration{t.Name, t.Description, t.Schema()})
		}
		body.Tools = []tools{all}
		body.ToolConfig = encodeChoice(r.ToolChoice)
	}
	return body, nil
}

func encodeMessages(messages []domain.Message) ([]any, error) {
	contents := []any{}
	names := map[string]string{} // Results repeat the name of their function.
	var results []part           // All results of one turn belong in one content.
	for i, m := range messages {
		if upstream.IsSystem(m) {
			return nil, domain.ErrSystemOrder
		}
		for _, c := range m.ToolCalls {
			names[c.ID] = c.Name
		}
		switch {
		case m.ProviderData != nil:
			if !ownContent(m.ProviderData.Data) {
				return nil, domain.ErrMessages
			}
			contents = append(contents, m.ProviderData.Data)
		case m.Role == domain.Tool:
			output := map[string]string{"output": strings.Join(upstream.Texts(m), "\n")}
			results = append(results, part{Result: &functionResponse{m.ToolCallID, names[m.ToolCallID], output}})
			if i+1 == len(messages) || messages[i+1].Role != domain.Tool {
				contents = append(contents, content{"user", results})
				results = nil
			}
		default:
			c, err := encodeContent(m)
			if err != nil {
				return nil, err
			}
			if len(c.Parts) > 0 {
				contents = append(contents, c)
			}
		}
	}
	return contents, nil
}

func encodeContent(m domain.Message) (content, error) {
	c := content{"user", parts(upstream.Texts(m))}
	if m.Role == domain.Assistant {
		c.Role = "model"
	}
	for i, call := range m.ToolCalls {
		args, err := upstream.Object(call.Arguments)
		if err != nil {
			return content{}, err
		}
		p := part{Call: &functionCall{call.ID, call.Name, args}}
		if i == 0 {
			p.Signature = placeholderSignature
		}
		c.Parts = append(c.Parts, p)
	}
	return c, nil
}

func encodeChoice(c domain.ToolChoice) *toolConfig {
	var config toolConfig
	switch c.Mode {
	case domain.ToolsNone:
		config.Calling.Mode = "NONE"
	case domain.ToolsRequired:
		config.Calling.Mode = "ANY"
	case domain.ToolNamed:
		config.Calling.Mode, config.Calling.Allowed = "ANY", []string{c.Name}
	default:
		return nil
	}
	return &config
}

func parts(texts []string) []part {
	var out []part
	for _, text := range texts {
		out = append(out, part{Text: text})
	}
	return out
}

// ownContent checks model content that a client sent back. Other part types
// could refer to files stored in the operator's account.
func ownContent(data json.RawMessage) bool {
	var c struct {
		Role  string                       `json:"role"`
		Parts []map[string]json.RawMessage `json:"parts"`
	}
	if json.Unmarshal(data, &c) != nil || c.Role != "model" || len(c.Parts) == 0 {
		return false
	}
	for _, p := range c.Parts {
		for field := range p {
			switch field {
			case "text", "thought", "thoughtSignature", "functionCall":
			default:
				return false
			}
		}
	}
	return true
}

// answer collects one or more partial responses. It keeps the parts, because
// signatures have to come back in place within the whole message.
type answer struct {
	id     string
	parts  []heldPart
	text   bool
	calls  int
	signed bool
	reason string
	usage  domain.Usage
	held   int
}

type heldPart struct {
	raw json.RawMessage
	// plain joins adjacent fragments of unsigned text.
	plain *strings.Builder
}

func (a *answer) add(resp response) ([]domain.StreamEvent, error) {
	if resp.ResponseID != "" {
		a.id = resp.ResponseID
	}
	if resp.Usage != nil {
		a.usage = resp.Usage.canonical()
	}
	if a.usage.Validate() != nil || len(resp.Candidates) > 1 {
		return nil, upstream.Malformed(a.id)
	}
	if len(resp.Candidates) == 0 {
		if resp.PromptFeedback.BlockReason != "" {
			a.reason = "SAFETY"
		}
		return nil, nil
	}
	candidate := resp.Candidates[0]
	if candidate.FinishReason != "" {
		a.reason = candidate.FinishReason
	}
	var message struct {
		Parts []json.RawMessage `json:"parts"`
	}
	if len(candidate.Content) > 0 && json.Unmarshal(candidate.Content, &message) != nil {
		return nil, upstream.Malformed(a.id)
	}
	var events []domain.StreamEvent
	for _, raw := range message.Parts {
		more, err := a.addPart(raw)
		if err != nil {
			return nil, err
		}
		events = append(events, more...)
	}
	return events, nil
}

func (a *answer) addPart(raw json.RawMessage) ([]domain.StreamEvent, error) {
	var p responsePart
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &p) != nil || json.Unmarshal(raw, &fields) != nil {
		return nil, upstream.Malformed(a.id)
	}
	a.signed = a.signed || p.ThoughtSignature != ""
	var events []domain.StreamEvent
	switch {
	case p.Thought:
	case p.Call != nil:
		if p.Call.Name == "" {
			return nil, upstream.Malformed(a.id)
		}
		if p.Call.ID == "" {
			// The result has to name its call, so both get this ID.
			p.Call.ID = "call_" + rand.Text()
			fields["functionCall"], _ = json.Marshal(p.Call)
			raw, _ = json.Marshal(fields)
		}
		events = a.call(*p.Call)
	case p.Text != nil:
		a.text = true
		events = upstream.TextEvent(*p.Text)
		if len(fields) == 1 {
			a.hold(*p.Text)
			return events, nil
		}
	case p.ThoughtSignature == "" || len(fields) > 1:
		// Nothing else was requested, so it cannot be passed on. A
		// signature can come in a part of its own.
		return nil, upstream.Malformed(a.id)
	}
	a.parts = append(a.parts, heldPart{raw: raw})
	return events, nil
}

func (a *answer) call(c functionCall) []domain.StreamEvent {
	args := string(c.Args)
	if args == "" || args == "null" {
		args = "{}"
	}
	index := a.calls
	a.calls++
	return upstream.CallEvent(domain.ToolCallDelta{Index: index, ID: c.ID, Name: c.Name, Arguments: args})
}

func (a *answer) hold(text string) {
	if text == "" {
		return
	}
	if n := len(a.parts); n == 0 || a.parts[n-1].plain == nil {
		a.parts = append(a.parts, heldPart{plain: &strings.Builder{}})
	}
	a.parts[len(a.parts)-1].plain.WriteString(text)
}

// finish returns the reason and, for a signed answer, the whole message.
func (a *answer) finish() (domain.FinishReason, json.RawMessage, error) {
	finish := domain.Unknown
	switch a.reason {
	case "STOP":
		finish = domain.Stop
	case "MAX_TOKENS", "CONTINUATION":
		finish = domain.Length
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII":
		finish = domain.Filtered
	case "":
		return "", nil, upstream.Malformed(a.id)
	}
	if finish == domain.Stop && !a.text && a.calls == 0 {
		return "", nil, upstream.Malformed(a.id)
	}
	if !a.signed {
		return finish, nil, nil
	}
	message := struct {
		Role  string            `json:"role"`
		Parts []json.RawMessage `json:"parts"`
	}{Role: "model"}
	for _, p := range a.parts {
		if p.plain != nil {
			p.raw, _ = json.Marshal(part{Text: p.plain.String()})
		}
		message.Parts = append(message.Parts, p.raw)
	}
	state, err := json.Marshal(message)
	if err != nil {
		return "", nil, upstream.Malformed(a.id)
	}
	if !ownContent(state) {
		return finish, nil, nil
	}
	return finish, state, nil
}

// failure classifies an error sent inside a stream by its HTTP-like code.
func failure(code int) error {
	pe := &domain.ProviderError{Kind: domain.UpstreamFailure}
	switch {
	case code == http.StatusTooManyRequests:
		pe.Kind, pe.Retryable = domain.RateLimited, true
	case code == http.StatusGatewayTimeout:
		pe.Kind, pe.Retryable = domain.Timeout, true
	case code >= 500:
		pe.Kind, pe.Retryable = domain.Unavailable, true
	}
	return pe
}

func classify(f upstream.Failure, pe *domain.ProviderError) error {
	var body struct {
		Error struct {
			Status  string `json:"status"`
			Details []struct {
				Type       string `json:"@type"`
				Reason     string `json:"reason"`
				RetryDelay string `json:"retryDelay"`
			} `json:"details"`
		} `json:"error"`
	}
	// The status alone decides when the body is not in the documented form.
	_ = json.Unmarshal(f.Body, &body)
	// Both are problems with the operator's project, reported as status 400.
	if body.Error.Status == "FAILED_PRECONDITION" {
		pe.Kind = domain.AuthFailed
	}
	for _, d := range body.Error.Details {
		if strings.HasPrefix(d.Reason, "API_KEY_") {
			pe.Kind = domain.AuthFailed
		}
		if delay, err := time.ParseDuration(d.RetryDelay); err == nil && delay > 0 && strings.HasSuffix(d.Type, "RetryInfo") {
			pe.RetryAfter = delay
		}
	}
	return nil
}
