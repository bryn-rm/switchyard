package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
)

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// stream sends an answer as server-sent events. The status is committed with
// the first event, so earlier failures still get an ordinary error response.
func (s server) stream(ctx context.Context, x *exchange, req domain.Request, usage bool) {
	model, events, err := s.Completer.Stream(ctx, req)
	if err != nil {
		x.fail(err)
		return
	}
	defer events.Close()
	event, err := next(events)
	if err != nil {
		x.fail(err)
		return
	}

	h := x.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no") // Asks proxies such as nginx not to wait.
	w := &chunkWriter{x: x, conn: http.NewResponseController(x), model: model, created: time.Now().Unix(), usage: usage, timeout: s.writeTimeout}
	x.WriteHeader(http.StatusOK)
	x.code, x.interrupted = codeAborted, true // Until an outcome is known.
	first := map[string]any{"role": domain.Assistant}
	if event.ToolCall == nil {
		// Without this, SDKs assemble an answer that has no text into a message
		// with null content, which is not valid history.
		first["content"] = ""
	}
	err = w.choice(first, nil)
	for err == nil {
		if err = w.event(event); err != nil || event.Finish != nil {
			break
		}
		event, err = next(events)
	}
	if err == nil {
		err = w.done()
	}
	if err == nil {
		x.code, x.interrupted = "", false
		return
	}
	if errors.Is(err, errClientGone) {
		err = context.Canceled
	}
	f := x.describe(err)
	x.code = f.code
	x.interrupted = !errors.Is(err, context.Canceled)
	// SDKs raise this as an error. Without [DONE], other clients can also tell
	// that the answer is incomplete.
	w.send(f.body())
}

// next returns one event that can be sent. The stream must not end before its
// outcome, and the public format must be able to express that outcome.
func next(events domain.Stream) (domain.StreamEvent, error) {
	event, err := events.Next()
	f := event.Finish
	if err == io.EOF || err == nil && f != nil && (!deliverable(f.Reason) || f.ProviderData != nil && !validData(f.ProviderData)) {
		err = &domain.ProviderError{Kind: domain.UpstreamFailure}
	}
	return event, err
}

var errClientGone = errors.New("client stopped reading")

type chunkWriter struct {
	x       *exchange
	conn    *http.ResponseController
	model   string
	created int64
	usage   bool
	timeout time.Duration
}

func (w *chunkWriter) event(e domain.StreamEvent) error {
	if t := e.ToolCall; t != nil {
		function := map[string]any{"arguments": t.Arguments}
		call := map[string]any{"index": t.Index, "function": function}
		if t.ID != "" {
			call["id"], call["type"], function["name"] = t.ID, "function", t.Name
		}
		return w.choice(map[string]any{"tool_calls": []any{call}}, nil)
	}
	f := e.Finish
	if f == nil {
		return w.choice(map[string]any{"content": e.Text}, nil)
	}
	delta := map[string]any{}
	if d := f.ProviderData; d != nil {
		delta["provider_data"] = providerData{Provider: d.Provider, Data: d.Data}
	}
	if err := w.choice(delta, f.Reason); err != nil || !w.usage || f.Usage.Source == domain.UsageUnknown {
		return err
	}
	return w.chunk([]any{}, wireUsage(f.Usage))
}

// choice sends a delta for the only choice. A nil finish becomes null.
func (w *chunkWriter) choice(delta map[string]any, finish any) error {
	return w.chunk([]any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}, nil)
}

func (w *chunkWriter) chunk(choices []any, usage map[string]any) error {
	chunk := map[string]any{
		"id":      w.x.completionID(),
		"object":  "chat.completion.chunk",
		"created": w.created,
		"model":   w.model,
		"choices": choices,
	}
	if w.usage {
		chunk["usage"] = usage // Null on every chunk but the last.
	}
	return w.send(chunk)
}

func (w *chunkWriter) send(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return w.write(data)
}

func (w *chunkWriter) done() error { return w.write([]byte("[DONE]")) }

// write blocks while the client is slow, which in turn stops reading from the
// provider. A client that takes nothing for the write timeout is cut off.
func (w *chunkWriter) write(data []byte) error {
	w.conn.SetWriteDeadline(time.Now().Add(w.timeout))
	if _, err := w.x.Write(append(append([]byte("data: "), data...), "\n\n"...)); err != nil {
		return errClientGone
	}
	if err := w.conn.Flush(); err != nil {
		return errClientGone
	}
	return nil
}
