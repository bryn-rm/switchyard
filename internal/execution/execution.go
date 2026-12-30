// Package execution runs provider attempts for validated requests.
package execution

import (
	"context"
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
	// Resolve returns the models that may serve a name, in order of preference.
	Resolve(name string) ([]providers.Candidate, error)
}

type Options struct {
	// MaxAttempts limits the provider calls for one request, over all models.
	MaxAttempts int
	// AttemptTimeout bounds one attempt while another model could still take
	// over. For a stream it runs until the first event. An attempt gets less
	// if the remaining models would otherwise run out of time.
	AttemptTimeout time.Duration
}

type Executor struct {
	models  Resolver
	logger  *slog.Logger
	options Options
	health  *health
}

func New(models Resolver, logger *slog.Logger, o Options) *Executor {
	return &Executor{models: models, logger: logger, options: o, health: newHealth(logger)}
}

// Complete makes attempts until one succeeds or no further one is allowed.
func (e *Executor) Complete(ctx context.Context, req domain.Request) (*domain.Response, error) {
	if req.Stream {
		return nil, domain.ErrUnsupported
	}
	var resp *domain.Response
	err := e.run(ctx, req, func(a *attempt, req domain.Request, p providers.Provider) error {
		defer a.cancel(nil)
		got, err := p.Complete(a.ctx, req)
		if err == nil && got == nil {
			err = &domain.ProviderError{Kind: domain.UpstreamFailure}
		}
		if err != nil {
			return a.fail(err)
		}
		if slices.ContainsFunc(got.Choices, func(c domain.Choice) bool { return c.FinishReason == domain.Unknown }) {
			return a.unusable(got.Usage)
		}
		a.complete(got.Usage)
		resp = got
		return nil
	})
	return resp, err
}

// Stream is Complete for a streamed answer. It waits for the first event,
// since no other attempt is possible once the client has received output. It
// also returns the ID of the model that answers.
func (e *Executor) Stream(ctx context.Context, req domain.Request) (string, domain.Stream, error) {
	req.Stream = true
	var model string
	var answer domain.Stream
	err := e.run(ctx, req, func(a *attempt, req domain.Request, p providers.Provider) error {
		upstream, err := p.Stream(a.ctx, req)
		if err == nil && upstream == nil {
			err = &domain.ProviderError{Kind: domain.UpstreamFailure}
		}
		if err != nil {
			defer a.cancel(nil)
			return a.fail(err)
		}
		s := &stream{Stream: upstream, attempt: a}
		first, err := s.Next()
		if err != nil {
			s.Close()
			return err
		}
		s.first = &first
		model, answer = req.Model.ID, s
		return nil
	})
	return model, answer, err
}

// attempt is one provider call. It ends with one log line and one verdict.
type attempt struct {
	*Executor
	request context.Context // Governs all attempts.
	ctx     context.Context // Governs this one.
	cancel  context.CancelCauseFunc
	timer   *time.Timer // Nil without a limit of its own.
	permit  permit
	start   time.Time
	begun   bool // A stream has sent its first event.
	attrs   []slog.Attr
	record  domain.Attempt
	report  func(domain.Attempt) // May be nil.
}

var errAttemptTimeout = errors.New("attempt timed out")

// start begins an attempt. A zero limit leaves only the request's deadline.
func (e *Executor) start(ctx context.Context, req domain.Request, number int, p permit, limit time.Duration, attrs ...slog.Attr) *attempt {
	now := time.Now()
	a := &attempt{Executor: e, request: ctx, permit: p, start: now, report: req.OnAttempt, record: domain.Attempt{
		ID: req.AttemptID, Provider: req.Model.Provider, Model: req.Model.ID, Number: number, Started: now,
	}, attrs: append([]slog.Attr{
		slog.String("request_id", req.RequestID),
		slog.String("attempt_id", req.AttemptID),
		slog.String("provider", req.Model.Provider),
		slog.String("model", req.Model.ID),
		slog.Bool("stream", req.Stream),
		slog.Int("attempt", number),
	}, attrs...)}
	a.ctx, a.cancel = context.WithCancelCause(ctx)
	if limit > 0 {
		a.timer = time.AfterFunc(limit, func() { a.cancel(errAttemptTimeout) })
	}
	return a
}

// begin lifts the attempt's own limit, unless it has already passed.
func (a *attempt) begin() bool {
	if a.timer != nil && !a.timer.Stop() {
		a.cancel(errAttemptTimeout)
		return false
	}
	a.begun = true
	a.permit = a.health.begin(a.permit)
	a.attrs = append(a.attrs, slog.Int64("first_event_ms", time.Since(a.start).Milliseconds()))
	return true
}

func (a *attempt) end(level slog.Level, message, outcome string, attrs ...slog.Attr) {
	if a.report != nil {
		a.record.Outcome, a.record.Finished = outcome, time.Now()
		a.report(a.record)
	}
	a.attrs = append(a.attrs, slog.Int64("duration_ms", time.Since(a.start).Milliseconds()))
	a.logger.LogAttrs(a.request, level, message, append(a.attrs, attrs...)...)
}

func (a *attempt) complete(u domain.Usage) {
	a.health.settle(a.permit, working, "")
	a.record.Usage = u
	a.end(slog.LevelInfo, "attempt completed", domain.OutcomeCompleted, tokens(u)...)
}

// unusable fails an answer that ended for a reason the gateway does not know.
// It cannot be delivered, but it has been paid for.
func (a *attempt) unusable(u domain.Usage) error {
	a.record.Usage = u
	a.attrs = append(a.attrs, tokens(u)...)
	return a.fail(&domain.ProviderError{Kind: domain.UpstreamFailure})
}

func tokens(u domain.Usage) []slog.Attr {
	if u.Source == domain.UsageUnknown {
		return nil
	}
	return []slog.Attr{slog.Int("input_tokens", u.Input), slog.Int("output_tokens", u.Output)}
}

func (a *attempt) fail(err error) error {
	limited := errors.Is(err, context.Canceled) && a.request.Err() == nil && context.Cause(a.ctx) == errAttemptTimeout
	if limited {
		// Not retryable, since the same model would probably be as slow again.
		err = &domain.ProviderError{Kind: domain.Timeout}
	}
	outcome := domain.Outcome(err)
	err, attrs := classify(err)
	v := a.judge(err)
	if limited {
		v = slow
	}
	a.health.settle(a.permit, v, kindOf(err))
	a.end(slog.LevelWarn, "attempt failed", outcome, attrs...)
	return err
}

func (a *attempt) judge(err error) verdict {
	switch kindOf(err) {
	case domain.RateLimited, domain.Unavailable, domain.UpstreamFailure:
		return failing
	case domain.Timeout:
		// The request's deadline blames the provider only if it had enough
		// time and sent nothing.
		if errors.Is(err, context.DeadlineExceeded) && (a.begun || time.Since(a.start) < a.options.AttemptTimeout) {
			return inconclusive
		}
		return failing
	case domain.Forbidden:
		return modelDown
	case domain.AuthFailed, domain.QuotaExhausted:
		return providerDown
	}
	return inconclusive
}

// kindOf is empty for errors that come from the client or its request.
func kindOf(err error) domain.ErrorKind {
	var pe *domain.ProviderError
	switch {
	case errors.As(err, &pe):
		return pe.Kind
	case errors.Is(err, context.DeadlineExceeded):
		return domain.Timeout
	}
	return ""
}

// stream checks a provider's events and ends the attempt with the stream.
type stream struct {
	domain.Stream
	attempt *attempt
	first   *domain.StreamEvent // Already read, but not yet returned.
	check   domain.StreamCheck
	ended   bool
	err     error
}

func (s *stream) Next() (domain.StreamEvent, error) {
	if s.first != nil {
		first := *s.first
		s.first = nil
		return first, nil
	}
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
	if f := event.Finish; err == nil && f != nil && f.Reason == domain.Unknown {
		s.ended = true
		s.err = s.attempt.unusable(f.Usage)
		return domain.StreamEvent{}, s.err
	}
	if err == nil && !s.attempt.begun && !s.attempt.begin() {
		err = context.Canceled
	}
	if err != nil {
		if s.err = err; !s.ended { // The outcome is logged only once.
			s.ended = true
			s.err = s.attempt.fail(err)
		}
		return domain.StreamEvent{}, s.err
	}
	s.attempt.record.Streamed += len(event.Text)
	if c := event.ToolCall; c != nil {
		s.attempt.record.Streamed += len(c.Name) + len(c.Arguments)
	}
	if event.Finish != nil && !s.ended {
		s.ended = true
		s.attempt.complete(event.Finish.Usage)
	}
	return event, nil
}

// Close logs a stream that its reader gave up on.
func (s *stream) Close() error {
	defer s.attempt.cancel(nil)
	if !s.ended {
		s.ended = true
		err := s.attempt.request.Err()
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
