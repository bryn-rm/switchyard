// Package execution runs provider attempts for validated requests.
package execution

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if req.Stream {
		return nil, domain.ErrUnsupported
	}
	model, provider, err := e.models.Resolve(req.RequestedModel)
	if err != nil {
		return nil, err
	}
	if err := model.Capabilities.Check(req); err != nil {
		return nil, err
	}
	req.Model = model
	req.AttemptID = rand.Text()
	req.Messages = ownProviderData(req.Messages, model.Provider)

	start := time.Now()
	resp, err := provider.Complete(ctx, req)
	attrs := []slog.Attr{
		slog.String("request_id", req.RequestID),
		slog.String("attempt_id", req.AttemptID),
		slog.String("provider", model.Provider),
		slog.String("model", model.ID),
		slog.Int64("duration_ms", time.Since(start).Milliseconds()),
	}
	if err == nil && resp == nil {
		err = &domain.ProviderError{Kind: domain.UpstreamFailure}
	}
	if err != nil {
		var detail []slog.Attr
		err, detail = classify(err)
		e.logger.LogAttrs(ctx, slog.LevelWarn, "attempt failed", append(attrs, detail...)...)
		return nil, err
	}
	if u := resp.Usage; u.Source != domain.UsageUnknown {
		attrs = append(attrs, slog.Int("input_tokens", u.Input), slog.Int("output_tokens", u.Output))
	}
	e.logger.LogAttrs(ctx, slog.LevelInfo, "attempt completed", attrs...)
	return resp, nil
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
