// Package admission holds each project to its limits and records its requests.
package admission

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
)

const (
	limitTimeout  = time.Second
	recordTimeout = 5 * time.Second
	// spare lets a request that ran until its deadline settle its own permit.
	// Its provider call has ended by then, so losing the permit does no harm.
	spare = 2 * time.Second
	// assumedOutput stands in for a missing output limit. The model's own
	// maximum would block most projects after one request.
	assumedOutput = 1000
	// closeTimeout is enough for a request to settle and be recorded.
	closeTimeout = limitTimeout + recordTimeout + time.Second
)

// Executor runs admitted requests.
type Executor interface {
	Complete(context.Context, domain.Request) (*domain.Response, error)
	Stream(context.Context, domain.Request) (string, domain.Stream, error)
}

type limiter interface {
	Acquire(ctx context.Context, c domain.Caller, id string, tokens int, lifetime time.Duration) error
	Settle(ctx context.Context, c domain.Caller, id string, unused int) error
}

type recorder interface {
	Record(context.Context, domain.RequestRecord) error
}

// Gate admits requests before they reach the executor. It refuses all of them
// while the limits cannot be checked.
type Gate struct {
	next           Executor
	limits         limiter
	records        recorder
	logger         *slog.Logger
	requestTimeout time.Duration

	mu      sync.Mutex // Guards closed, so that running is not used after Close.
	closed  bool
	running sync.WaitGroup // Admitted requests until they are recorded.
}

// New needs the longest time that a request can run, after which its permit
// may be given to another.
func New(next Executor, l limiter, r recorder, logger *slog.Logger, requestTimeout time.Duration) *Gate {
	return &Gate{next: next, limits: l, records: r, logger: logger, requestTimeout: requestTimeout}
}

// Close refuses new requests and waits until the others have settled and are
// recorded, or have failed to be. It gives up on requests that do not end soon,
// so cancel them first.
func (g *Gate) Close() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	done := make(chan struct{})
	go func() { g.running.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(closeTimeout):
		g.logger.Warn("requests still running, their permits expire later")
	}
}

func (g *Gate) enter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.closed {
		g.running.Add(1)
	}
	return !g.closed
}

func (g *Gate) Complete(ctx context.Context, req domain.Request) (*domain.Response, error) {
	t, err := g.admit(ctx, &req)
	if err != nil {
		return nil, err
	}
	err = errors.New("aborted") // Stays if the executor panics.
	defer func() { t.finish(err) }()
	var resp *domain.Response
	resp, err = g.next.Complete(ctx, req)
	return resp, err
}

func (g *Gate) Stream(ctx context.Context, req domain.Request) (string, domain.Stream, error) {
	t, err := g.admit(ctx, &req)
	if err != nil {
		return "", nil, err
	}
	started := false
	err = errors.New("aborted")
	defer func() {
		if !started {
			t.finish(err)
		}
	}()
	var model string
	var s domain.Stream
	if model, s, err = g.next.Stream(ctx, req); err != nil {
		return "", nil, err
	}
	started = true
	return model, &stream{Stream: s, ticket: t}, nil
}

// ticket is one admitted request.
type ticket struct {
	gate     *Gate
	ctx      context.Context
	caller   domain.Caller
	input    int // The estimate's share for the prompt.
	estimate int
	record   domain.RequestRecord
	once     sync.Once
}

func (g *Gate) admit(ctx context.Context, req *domain.Request) (*ticket, error) {
	if req.Caller == nil {
		return nil, fmt.Errorf("%w: request without a project", domain.ErrStateUnavailable)
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	c := *req.Caller
	input, tokens, err := estimate(*req, c.Limits.TokensPerMinute)
	if err != nil {
		return nil, err
	}
	if !g.enter() {
		return nil, fmt.Errorf("%w: shutting down", domain.ErrStateUnavailable)
	}
	admitted := false
	defer func() {
		if !admitted {
			g.running.Done()
		}
	}()
	limited, cancel := context.WithTimeout(ctx, limitTimeout)
	defer cancel()
	if err := g.limits.Acquire(limited, c, req.RequestID, tokens, g.requestTimeout+spare); err != nil {
		var over *domain.LimitError
		if errors.As(err, &over) {
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Only the text, so that this timeout is not taken for the request's.
		return nil, fmt.Errorf("%w: Redis: %v", domain.ErrStateUnavailable, err)
	}
	admitted = true
	t := &ticket{gate: g, ctx: ctx, caller: c, input: input, estimate: tokens, record: domain.RequestRecord{
		ID: req.RequestID, ProjectID: c.ProjectID, KeyID: c.KeyID, RequestedModel: req.RequestedModel, Stream: req.Stream, Started: time.Now(),
	}}
	req.OnAttempt = func(a domain.Attempt) { t.record.Attempts = append(t.record.Attempts, a) }
	return t, nil
}

// finish settles the request once, even if the client has left.
func (t *ticket) finish(err error) {
	t.once.Do(func() {
		g, id := t.gate, t.record.ID
		used := 0
		for _, a := range t.record.Attempts {
			used += tokensUsed(a, t.input, t.estimate)
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.ctx), limitTimeout)
		defer cancel()
		if err := g.limits.Settle(ctx, t.caller, id, t.estimate-used); err != nil {
			// The limiter tries again for a while. If that fails too, the permit
			// expires and the estimate stands in for the usage.
			g.logger.Warn("limits not settled", "request_id", id, "error", err.Error())
		}

		t.record.Outcome, t.record.Finished = domain.Outcome(err), time.Now()
		if t.record.Outcome == domain.OutcomeRequest && len(t.record.Attempts) == 0 {
			g.running.Done()
			return // No model could have served it.
		}
		// The answer does not wait for this.
		go func() {
			defer g.running.Done()
			ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
			defer cancel()
			if err := g.records.Record(ctx, t.record); err != nil {
				g.logger.Error("request not recorded", "request_id", id, "error", err.Error())
			}
		}()
	})
}

// tokensUsed counts an attempt that reported nothing as the whole estimate, or
// as what it streamed if that is more. It is free if the provider turned it away
// before doing any work.
func tokensUsed(a domain.Attempt, input, estimate int) int {
	if a.Usage.Source != domain.UsageUnknown {
		return a.Usage.Input + a.Usage.Output
	}
	if a.Streamed > 0 {
		return max(estimate, input+tokens(a.Streamed))
	}
	switch domain.ErrorKind(a.Outcome) {
	case domain.RateLimited, domain.Unavailable, domain.AuthFailed, domain.Forbidden, domain.QuotaExhausted, domain.Rejected, domain.OutcomeRequest:
		return 0
	}
	return estimate
}

// tokens guesses how many tokens a text has, at four bytes each.
func tokens(size int) int { return (size + 3) / 4 }

// estimate guesses the tokens of a request's prompt, and of the prompt and
// output together, before it runs. It leaves out provider data, whose size says
// little about its tokens.
func estimate(req domain.Request, limit int) (input, total int, err error) {
	size := 0
	for _, m := range req.Messages {
		for _, b := range m.Content {
			size += len(b.Text)
		}
		for _, c := range m.ToolCalls {
			size += len(c.Name) + len(c.Arguments)
		}
	}
	for _, t := range req.Tools {
		size += len(t.Name) + len(t.Description) + len(t.Parameters)
	}
	input = tokens(size)
	if req.MaxTokens != nil {
		total = input + *req.MaxTokens
	} else {
		total = input + min(assumedOutput, max(0, limit-input))
	}
	if total < 0 || total > limit { // Waiting would not help.
		return 0, 0, domain.ErrTokenLimit
	}
	return input, total, nil
}

// stream settles as soon as the outcome is known, before the client sees it.
// Its next request then finds the permit free.
type stream struct {
	domain.Stream
	ticket *ticket
}

func (s *stream) Next() (domain.StreamEvent, error) {
	event, err := s.Stream.Next()
	if err != nil && err != io.EOF || err == nil && event.Finish != nil {
		s.ticket.finish(err)
	}
	return event, err
}

func (s *stream) Close() error {
	closing := s.Stream.Close() // Ends the attempt, whose usage finish needs.
	err := s.ticket.ctx.Err()
	if err == nil {
		err = context.Canceled
	}
	s.ticket.finish(err)
	return closing
}
