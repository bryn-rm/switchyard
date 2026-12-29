// Package execution runs provider attempts for validated requests.
package execution

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
)

type Resolver interface {
	Resolve(name string) (domain.Model, providers.Provider, error)
}

type Executor struct {
	models Resolver
	logger *slog.Logger
}

func New(models Resolver, logger *slog.Logger) *Executor {
	return &Executor{models: models, logger: logger}
}

// Complete resolves the model once and makes one attempt, without fallback.
func (e *Executor) Complete(ctx context.Context, req domain.Request) (*domain.Response, error) {
	if req.Stream {
		return nil, domain.ErrUnsupported
	}
	req, provider, err := e.prepare(ctx, req)
	if err != nil {
		return nil, err
	}
	a := e.start(ctx, req)
	resp, err := provider.Complete(ctx, req)
	if err == nil && resp == nil {
		err = &domain.ProviderError{Kind: domain.UpstreamFailure}
	}
	if err != nil {
		return nil, a.fail(err)
	}
	a.complete(resp.Usage)
	return resp, nil
}

// Stream is Complete for a streamed answer. It also returns the resolved model
// ID, which the client sees before the outcome is known.
func (e *Executor) Stream(ctx context.Context, req domain.Request) (string, domain.Stream, error) {
	req.Stream = true
	req, provider, err := e.prepare(ctx, req)
	if err != nil {
		return "", nil, err
	}
	a := e.start(ctx, req)
	upstream, err := provider.Stream(ctx, req)
	if err == nil && upstream == nil {
		err = &domain.ProviderError{Kind: domain.UpstreamFailure}
	}
	if err != nil {
		return "", nil, a.fail(err)
	}
	return req.Model.ID, &stream{Stream: upstream, attempt: a}, nil
}

func (e *Executor) prepare(ctx context.Context, req domain.Request) (domain.Request, providers.Provider, error) {
	if err := ctx.Err(); err != nil {
		return req, nil, err
	}
	if err := req.Validate(); err != nil {
		return req, nil, err
	}
	model, provider, err := e.models.Resolve(req.RequestedModel)
	if err != nil {
		return req, nil, err
	}
	if err := model.Capabilities.Check(req); err != nil {
		return req, nil, err
	}
	req.Model = model
	req.AttemptID = rand.Text()
	req.Messages = ownProviderData(req.Messages, model.Provider)
	return req, provider, nil
}

// attempt writes one log line for one provider call.
type attempt struct {
	ctx    context.Context
	logger *slog.Logger
	start  time.Time
	attrs  []slog.Attr
}

func (e *Executor) start(ctx context.Context, req domain.Request) *attempt {
	return &attempt{ctx: ctx, logger: e.logger, start: time.Now(), attrs: []slog.Attr{
		slog.String("request_id", req.RequestID),
		slog.String("attempt_id", req.AttemptID),
		slog.String("provider", req.Model.Provider),
		slog.String("model", req.Model.ID),
		slog.Bool("stream", req.Stream),
	}}
}

func (a *attempt) log(level slog.Level, message string, attrs ...slog.Attr) {
	a.attrs = append(a.attrs, slog.Int64("duration_ms", time.Since(a.start).Milliseconds()))
	a.logger.LogAttrs(a.ctx, level, message, append(a.attrs, attrs...)...)
}

func (a *attempt) complete(u domain.Usage) {
	if u.Source == domain.UsageUnknown {
		a.log(slog.LevelInfo, "attempt completed")
		return
	}
	a.log(slog.LevelInfo, "attempt completed", slog.Int("input_tokens", u.Input), slog.Int("output_tokens", u.Output))
}

func (a *attempt) fail(err error) error {
	err, attrs := classify(err)
	a.log(slog.LevelWarn, "attempt failed", attrs...)
	return err
}

// stream checks a provider's events and logs the attempt when it ends.
type stream struct {
	domain.Stream
	attempt *attempt
	check   domain.StreamCheck
	begun   bool
	ended   bool
	err     error
}

func (s *stream) Next() (domain.StreamEvent, error) {
	if s.err != nil {
		return domain.StreamEvent{}, s.err
	}
	event, err := s.Stream.Next()
	if s.check.Next(event, err) != nil {
		err = &domain.ProviderError{Kind: domain.UpstreamFailure}
	}
	if err == io.EOF {
		s.err = err
		return domain.StreamEvent{}, err
	}
	if err != nil {
		if s.err = err; !s.ended { // The outcome is logged only once.
			s.ended = true
			s.err = s.attempt.fail(err)
		}
		return domain.StreamEvent{}, s.err
	}
	if !s.begun {
		s.begun = true
		s.attempt.attrs = append(s.attempt.attrs, slog.Int64("first_event_ms", time.Since(s.attempt.start).Milliseconds()))
	}
	if event.Finish != nil && !s.ended {
		s.ended = true
		s.attempt.complete(event.Finish.Usage)
	}
	return event, nil
}

// Close logs a stream that its reader gave up on.
func (s *stream) Close() error {
	if !s.ended {
		s.ended = true
		err := s.attempt.ctx.Err()
		if err == nil {
			err = context.Canceled
		}
		s.attempt.fail(err)
	}
	return s.Stream.Close()
}

// ownProviderData drops opaque state belonging to other providers. It copies
// before changing anything so that another attempt can still see the original.
func ownProviderData(messages []domain.Message, provider string) []domain.Message {
	messages = slices.Clone(messages)
	for i, m := range messages {
		if m.ProviderData != nil && m.ProviderData.Provider != provider {
			messages[i].ProviderData = nil
		}
	}
	return messages
}

// classify replaces errors outside the provider contract with a generic
// failure. Their text may hold credentials or prompts, so only the type is logged.
func classify(err error) (error, []slog.Attr) {
	var pe *domain.ProviderError
	var re domain.RequestError
	switch {
	case errors.As(err, &pe):
		attrs := []slog.Attr{slog.String("error_kind", string(pe.Kind)), slog.Bool("retryable", pe.Retryable)}
		if pe.UpstreamID != "" {
			attrs = append(attrs, slog.String("upstream_id", pe.UpstreamID))
		}
		return err, attrs
	case errors.As(err, &re):
		return err, []slog.Attr{slog.String("error_kind", "request"), slog.String("error", re.Error())}
	case errors.Is(err, context.Canceled):
		return err, []slog.Attr{slog.String("error_kind", "cancelled")}
	case errors.Is(err, context.DeadlineExceeded):
		return err, []slog.Attr{slog.String("error_kind", "deadline")}
	}
	return &domain.ProviderError{Kind: domain.UpstreamFailure}, []slog.Attr{
		slog.String("error_kind", "unclassified"), slog.String("error_type", fmt.Sprintf("%T", err)),
	}
}
