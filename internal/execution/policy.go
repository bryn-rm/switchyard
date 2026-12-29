package execution

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	mathrand "math/rand/v2"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
)

const (
	firstDelay = 500 * time.Millisecond // Doubles with each retry of a model.
	// maxDelay is the longest wait for a retry. Clients can wait for longer
	// ones themselves, without holding a connection.
	maxDelay = 5 * time.Second
)

// run calls try for one candidate after another. Each remaining candidate
// keeps one attempt in reserve, and only spare ones retry the same model.
func (e *Executor) run(ctx context.Context, req domain.Request, try func(*attempt, domain.Request, providers.Provider) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := req.Validate(); err != nil {
		return err
	}
	candidates, err := e.models.Resolve(req.RequestedModel)
	if err != nil {
		return err
	}
	var failed, paused, rejected error // The most telling one is returned.
	after := ""                        // Why the previous attempt or candidate did not serve.
	eligible := candidates[:0:0]
	for _, c := range candidates {
		if err := c.Model.Capabilities.Check(req); err != nil {
			rejected = first(rejected, err)
			after = "ineligible"
			e.skip(ctx, req, c.Model, after, len(candidates))
			continue
		}
		eligible = append(eligible, c)
	}
	if len(eligible) > 0 && eligible[0].Model.ID == candidates[0].Model.ID {
		after = "" // The first choice is still in the running.
	}

	attempts := 0
	for i, c := range eligible {
		for retry := 0; attempts < max(1, e.options.MaxAttempts); retry++ {
			p, err := e.health.admit(c.Model)
			if err != nil {
				paused = first(paused, err)
				after = "paused"
				e.skip(ctx, req, c.Model, after, len(candidates))
				break
			}
			attempts++
			left := e.options.MaxAttempts - attempts
			others := e.available(eligible[i+1:])
			limit := time.Duration(0)
			if left > 0 && others > 0 {
				limit = e.options.AttemptTimeout
				if deadline, ok := ctx.Deadline(); ok {
					// Leave an equal share of the time for each further model.
					limit = min(limit, time.Until(deadline)/time.Duration(min(left, others)+1))
				}
			}
			trigger := "initial"
			if retry > 0 {
				trigger = "retry"
			} else if after != "" {
				trigger = "fallback"
			}
			attrs := []slog.Attr{slog.Int("attempt", attempts), slog.String("trigger", trigger)}
			if after != "" {
				attrs = append(attrs, slog.String("after", after))
			}

			r := req
			r.Model = c.Model
			r.AttemptID = rand.Text()
			r.Messages = ownProviderData(req.Messages, c.Model.Provider)
			err = try(e.start(ctx, r, p, limit, attrs...), r, c.Provider)
			if err == nil {
				return nil
			}
			var pe *domain.ProviderError
			var re domain.RequestError
			switch {
			case ctx.Err() != nil:
				return err
			case errors.As(err, &pe) && pe.Kind != domain.Rejected:
				failed, after = err, string(pe.Kind)
			case errors.As(err, &re):
				// Valid in itself, but not for this model.
				rejected, after = first(rejected, err), "request"
			default:
				return err
			}
			if pe == nil || !pe.Retryable || left <= others || !e.health.available(c.Model) {
				break // The last condition is for a failure that began a pause.
			}
			delay := backoff(retry)
			if pe.RetryAfter > delay {
				if others > 0 {
					break // Another model can answer sooner.
				}
				delay += pe.RetryAfter
			}
			if deadline, ok := ctx.Deadline(); delay > maxDelay || ok && time.Until(deadline) <= delay {
				break
			}
			if err := wait(ctx, delay); err != nil {
				return err
			}
		}
	}
	return first(first(failed, paused), rejected)
}

func (e *Executor) available(candidates []providers.Candidate) int {
	n := 0
	for _, c := range candidates {
		if e.health.available(c.Model) {
			n++
		}
	}
	return n
}

// skip records a candidate that got no attempt.
func (e *Executor) skip(ctx context.Context, req domain.Request, m domain.Model, reason string, candidates int) {
	if candidates == 1 && reason == "ineligible" {
		return // An ordinary client error, which the request log shows.
	}
	e.logger.LogAttrs(ctx, slog.LevelInfo, "model skipped",
		slog.String("request_id", req.RequestID), slog.String("model", m.ID), slog.String("reason", reason))
}

func first(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

// backoff returns between half and all of the retry's delay, so that clients
// that failed together do not all return together.
func backoff(retry int) time.Duration {
	d := min(firstDelay<<min(retry, 10), maxDelay)
	return d/2 + mathrand.N(d/2)
}

func wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}
