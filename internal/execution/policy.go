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
	"github.com/bryn-rm/switchyard/internal/wait"
)

const (
	firstDelay = 500 * time.Millisecond // Doubles with each retry of a model.
	// maxDelay is the longest wait for a retry. Clients can wait for longer
	// ones themselves, without holding a connection.
	maxDelay = 5 * time.Second
)

// tryFunc makes one attempt and returns its error, if any.
type tryFunc func(*attempt, domain.Request, providers.Provider) error

// recovery is the state of one request over all of its attempts.
type recovery struct {
	*Executor
	ctx        context.Context
	req        domain.Request
	try        tryFunc
	candidates int // Models behind the requested name.
	attempts   int
	after      string // Why the previous attempt or candidate did not serve.

	failed, paused, rejected error // The most telling one is returned.
}

// run calls try for one candidate after another. Each remaining candidate
// keeps one attempt in reserve, and only spare ones retry the same model.
func (e *Executor) run(ctx context.Context, req domain.Request, try tryFunc) error {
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
	r := &recovery{Executor: e, ctx: ctx, req: req, try: try, candidates: len(candidates)}
	eligible := r.eligible(candidates)
	for i, c := range eligible {
		if done, err := r.serve(c, eligible[i+1:]); done {
			return err
		}
	}
	return first(first(r.failed, r.paused), r.rejected)
}

// eligible drops candidates that lack a requested feature.
func (r *recovery) eligible(candidates []providers.Candidate) []providers.Candidate {
	var eligible []providers.Candidate
	for _, c := range candidates {
		if err := c.Model.Capabilities.Check(r.req); err != nil {
			r.rejected = first(r.rejected, err)
			r.skip(c.Model, "ineligible")
			continue
		}
		eligible = append(eligible, c)
	}
	if len(eligible) > 0 && eligible[0].Model.ID == candidates[0].Model.ID {
		r.after = "" // The first choice is still in the running.
	}
	return eligible
}

// serve makes attempts with one candidate. It reports whether the request is
// done, or else should move on to the rest.
func (r *recovery) serve(c providers.Candidate, rest []providers.Candidate) (done bool, err error) {
	for retry := 0; r.attempts < max(1, r.options.MaxAttempts); retry++ {
		p, err := r.health.admit(c.Model)
		if err != nil {
			r.paused = first(r.paused, err)
			r.skip(c.Model, "paused")
			return false, nil
		}
		r.attempts++
		others := r.available(rest)
		err = r.attempt(c, p, retry, others)
		if err == nil || !r.recoverable(err) {
			return true, err
		}
		delay, ok := r.retryDelay(c.Model, err, retry, others)
		if !ok {
			return false, nil
		}
		if err := wait.For(r.ctx, delay); err != nil {
			return true, err
		}
	}
	return false, nil
}

// left is how many further attempts are allowed.
func (r *recovery) left() int { return r.options.MaxAttempts - r.attempts }

func (r *recovery) attempt(c providers.Candidate, p permit, retry, others int) error {
	trigger := "initial"
	if retry > 0 {
		trigger = "retry"
	} else if r.after != "" {
		trigger = "fallback"
	}
	attrs := []slog.Attr{slog.String("trigger", trigger)}
	if r.after != "" {
		attrs = append(attrs, slog.String("after", r.after))
	}
	req := r.req
	req.Model = c.Model
	req.AttemptID = rand.Text()
	req.Messages = ownProviderData(req.Messages, c.Model.Provider)
	return r.try(r.start(r.ctx, req, r.attempts, p, r.timeLimit(others), attrs...), req, c.Provider)
}

// timeLimit bounds an attempt while another model could take over. Zero leaves
// only the request's deadline.
func (r *recovery) timeLimit(others int) time.Duration {
	if r.left() <= 0 || others == 0 {
		return 0
	}
	limit := r.options.AttemptTimeout
	if deadline, ok := r.ctx.Deadline(); ok {
		// Leave an equal share of the time for each further model.
		limit = min(limit, time.Until(deadline)/time.Duration(min(r.left(), others)+1))
	}
	return limit
}

// recoverable notes why an attempt failed, and reports whether another attempt
// or model could still serve the request.
func (r *recovery) recoverable(err error) bool {
	var pe *domain.ProviderError
	var re domain.RequestError
	switch {
	case r.ctx.Err() != nil:
		return false
	case errors.As(err, &pe) && pe.Kind != domain.Rejected:
		r.failed, r.after = err, string(pe.Kind)
	case errors.As(err, &re):
		// Valid in itself, but not for this model.
		r.rejected, r.after = first(r.rejected, err), domain.OutcomeRequest
	default:
		return false
	}
	return true
}

// retryDelay returns the wait before the same model gets another attempt, or
// false if it should not.
func (r *recovery) retryDelay(m domain.Model, err error, retry, others int) (time.Duration, bool) {
	var pe *domain.ProviderError
	if !errors.As(err, &pe) || !pe.Retryable || r.left() <= others || !r.health.available(m) {
		return 0, false // The last condition is for a failure that began a pause.
	}
	delay := backoff(retry)
	if pe.RetryAfter > delay {
		if others > 0 {
			return 0, false // Another model can answer sooner.
		}
		delay += pe.RetryAfter
	}
	if deadline, ok := r.ctx.Deadline(); delay > maxDelay || ok && time.Until(deadline) <= delay {
		return 0, false
	}
	return delay, true
}

// skip passes over a candidate without an attempt.
func (r *recovery) skip(m domain.Model, reason string) {
	r.after = reason
	if r.candidates == 1 && reason == "ineligible" {
		return // An ordinary client error, which the request log shows.
	}
	r.logger.LogAttrs(r.ctx, slog.LevelInfo, "model skipped",
		slog.String("request_id", r.req.RequestID), slog.String("model", m.ID), slog.String("reason", reason))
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
