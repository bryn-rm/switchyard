// Package upstream holds what provider adapters share: bounded JSON exchanges
// and event streams over HTTP, with failures classified as domain errors.
package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
)

const (
	maxResponseBytes = 16 << 20
	maxErrorBytes    = 64 << 10
)

// Failure is an unsuccessful HTTP response. Body is for classification only,
// since it can echo parts of the request.
type Failure struct {
	Status int
	Body   []byte
}

// Client makes single attempts against one provider.
type Client struct {
	// Header is sent with every request and can hold credentials.
	Header http.Header
	// RequestIDHeader names the response header with the provider's own ID.
	RequestIDHeader string
	// Classify adjusts the classification made from the status code. It may
	// change pe or return a domain.RequestError instead.
	Classify func(f Failure, pe *domain.ProviderError) error

	http *http.Client
}

// NewClient returns a client that never follows redirects, which could carry
// credentials or prompts elsewhere. Waiting is bounded by each call's context.
func NewClient(header http.Header, requestIDHeader string, classify func(Failure, *domain.ProviderError) error) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	transport.MaxIdleConnsPerHost = 32
	return &Client{
		Header: header, RequestIDHeader: requestIDHeader, Classify: classify,
		http: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Post sends in as JSON, decodes a 200 response into out and returns the
// provider's request ID. Errors follow the provider contract and hold no
// upstream text.
func (c *Client) Post(ctx context.Context, url string, in, out any) (string, error) {
	resp, id, err := c.send(ctx, url, in, "application/json")
	if err != nil {
		return id, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return id, transportError(ctx, err, id)
	}
	// A body cut off at the limit is no longer valid JSON.
	if json.Unmarshal(data, out) != nil {
		return id, Malformed(id)
	}
	return id, nil
}

// send makes the request and classifies any status but 200.
func (c *Client) send(ctx context.Context, url string, in any, accept string) (*http.Response, string, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, "", Malformed("")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, "", Malformed("")
	}
	for name, values := range c.Header {
		req.Header[name] = values
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", accept)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", transportError(ctx, err, "")
	}
	id := printable(resp.Header.Get(c.RequestIDHeader))
	if resp.StatusCode == http.StatusOK {
		return resp, id, nil
	}
	defer resp.Body.Close()
	// The status already says what failed, even if its body is cut short.
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
	if ctx.Err() != nil {
		return nil, id, ctx.Err()
	}
	return nil, id, c.classify(resp, data, id)
}

// Malformed reports a response that breaks the provider's own protocol.
func Malformed(id string) error {
	return &domain.ProviderError{Kind: domain.UpstreamFailure, UpstreamID: id}
}

func transportError(ctx context.Context, err error, id string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	pe := &domain.ProviderError{Kind: domain.Unavailable, Retryable: true, UpstreamID: id}
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		pe.Kind = domain.Timeout
	}
	return pe
}

func (c *Client) classify(resp *http.Response, body []byte, id string) error {
	pe := &domain.ProviderError{Kind: domain.UpstreamFailure, UpstreamID: id}
	switch s := resp.StatusCode; {
	case s == http.StatusUnauthorized:
		pe.Kind = domain.AuthFailed
	case s == http.StatusForbidden:
		pe.Kind = domain.Forbidden
	case s == http.StatusPaymentRequired:
		pe.Kind = domain.QuotaExhausted
	case s == http.StatusNotFound:
		return domain.ErrModelNotFound
	case s == http.StatusRequestTimeout || s == http.StatusGatewayTimeout:
		pe.Kind, pe.Retryable = domain.Timeout, true
	case s == http.StatusTooManyRequests:
		pe.Kind, pe.Retryable = domain.RateLimited, true
	case s >= 400 && s < 500:
		pe.Kind = domain.Rejected
	case s >= 500:
		pe.Kind, pe.Retryable = domain.Unavailable, true
	}
	pe.RetryAfter = retryAfter(resp.Header, time.Now())
	if c.Classify != nil {
		if err := c.Classify(Failure{resp.StatusCode, body}, pe); err != nil {
			return err
		}
	}
	if resp.Header.Get("X-Should-Retry") == "false" {
		pe.Retryable = false
	}
	if !pe.Retryable {
		pe.RetryAfter = 0
	}
	return pe
}

// retryAfter reads a delay in milliseconds, in seconds or as an HTTP date.
func retryAfter(h http.Header, now time.Time) time.Duration {
	if ms, err := strconv.ParseInt(h.Get("Retry-After-Ms"), 10, 32); err == nil && ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	value := h.Get("Retry-After")
	if s, err := strconv.ParseInt(value, 10, 32); err == nil {
		return time.Duration(max(s, 0)) * time.Second
	}
	if t, err := http.ParseTime(value); err == nil {
		return max(t.Sub(now), 0)
	}
	return 0
}

// printable bounds an upstream value before it reaches the logs.
func printable(s string) string {
	if len(s) > 128 || strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return ""
	}
	return s
}

// SplitSystem separates the instructions that open a conversation from the
// messages after them, for APIs that take instructions on their own.
func SplitSystem(messages []domain.Message) (system []string, rest []domain.Message) {
	for i, m := range messages {
		if !IsSystem(m) {
			return system, messages[i:]
		}
		system = append(system, Texts(m)...)
	}
	return system, nil
}

// IsSystem reports whether m carries instructions rather than conversation.
func IsSystem(m domain.Message) bool { return m.Role == domain.System || m.Role == domain.Developer }

// Texts returns the message's text blocks without blank ones, which some
// providers reject.
func Texts(m domain.Message) []string {
	var texts []string
	for _, b := range m.Content {
		if strings.TrimSpace(b.Text) != "" {
			texts = append(texts, b.Text)
		}
	}
	return texts
}

// Object checks tool arguments for providers that take them as JSON objects.
// Models can leave them empty for a tool without parameters.
func Object(arguments string) (json.RawMessage, error) {
	raw := bytes.TrimSpace([]byte(arguments))
	if len(raw) == 0 {
		return json.RawMessage("{}"), nil
	}
	if raw[0] != '{' || !json.Valid(raw) {
		return nil, domain.ErrToolArguments
	}
	return raw, nil
}

// Completion builds the canonical response for one assistant message. A normal
// stop with tool calls means that the model waits for their results.
func Completion(r domain.Request, texts []string, calls []domain.ToolCall, finish domain.FinishReason, usage domain.Usage, state json.RawMessage) *domain.Response {
	if len(texts) == 0 && len(calls) == 0 {
		texts = []string{""}
	}
	if finish == domain.Stop && len(calls) > 0 {
		finish = domain.ToolCalls
	}
	message := domain.Message{Role: domain.Assistant, ToolCalls: calls}
	for _, text := range texts {
		message.Content = append(message.Content, domain.ContentBlock{Type: "text", Text: text})
	}
	if state != nil {
		message.ProviderData = &domain.ProviderData{Provider: r.Model.Provider, Data: state}
	}
	return &domain.Response{
		Model:   r.Model.ID,
		Choices: []domain.Choice{{Message: message, FinishReason: finish}},
		Usage:   usage,
	}
}
