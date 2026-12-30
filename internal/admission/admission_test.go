package admission

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
)

// world stands in for Redis, PostgreSQL and execution, and notes their order.
type world struct {
	events     []string
	acquireErr error
	settleErr  error
	recordErr  error
	slow       time.Duration // How long Redis takes to answer.
	attempts   []domain.Attempt
	err        error
	aborts     bool
	leave      func() // Cancels the request during the attempt.
	stream     []domain.StreamEvent
	settleCtx  error
	records    []domain.RequestRecord
}

func (w *world) note(format string, args ...any) {
	w.events = append(w.events, fmt.Sprintf(format, args...))
}

func (w *world) Acquire(ctx context.Context, c domain.Caller, id string, tokens int, lifetime time.Duration) error {
	w.note("acquire %s %s %d %v", c.ProjectID, id, tokens, lifetime)
	select {
	case <-time.After(w.slow):
		return w.acquireErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *world) Settle(ctx context.Context, c domain.Caller, id string, unused int) error {
	w.note("settle %s %s %d", c.ProjectID, id, unused)
	w.settleCtx = ctx.Err()
	return w.settleErr
}

func (w *world) Record(_ context.Context, r domain.RequestRecord) error {
	time.Sleep(time.Second)
	w.records = append(w.records, r)
	return w.recordErr
}

func (w *world) Complete(_ context.Context, r domain.Request) (*domain.Response, error) {
	w.note("complete")
	for _, a := range w.attempts {
		r.OnAttempt(a)
	}
	if w.leave != nil {
		w.leave()
	}
	if w.aborts {
		panic("bug")
	}
	if w.err != nil {
		return nil, w.err
	}
	return &domain.Response{Model: "p/x"}, nil
}

func (w *world) Stream(_ context.Context, r domain.Request) (string, domain.Stream, error) {
	w.note("stream")
	if w.err != nil && w.stream == nil {
		return "", nil, w.err
	}
	return "p/x", &answer{w, r}, nil
}

// answer reports its attempts when it ends, as execution does.
type answer struct {
	w *world
	r domain.Request
}

func (a *answer) report() {
	for _, t := range a.w.attempts {
		a.r.OnAttempt(t)
	}
	a.w.attempts = nil
}

func (a *answer) Next() (domain.StreamEvent, error) {
	if len(a.w.stream) == 0 {
		if a.w.err != nil {
			a.report()
			return domain.StreamEvent{}, a.w.err
		}
		return domain.StreamEvent{}, io.EOF
	}
	e := a.w.stream[0]
	a.w.stream = a.w.stream[1:]
	if e.Finish != nil {
		a.report()
	}
	return e, nil
}

func (a *answer) Close() error {
	a.report()
	a.w.note("close")
	return nil
}

func gate(w *world) (*Gate, *bytes.Buffer) {
	logs := &bytes.Buffer{}
	return New(w, w, w, slog.New(slog.NewJSONHandler(logs, nil)), time.Minute), logs
}

// request is estimated at 2 tokens of input and 10 of output.
func request() domain.Request {
	limit := 10
	return domain.Request{RequestID: "r", RequestedModel: "fast", MaxTokens: &limit,
		Caller:   &domain.Caller{ProjectID: "a", KeyID: "k", Limits: domain.Limits{RequestsPerMinute: 1, TokensPerMinute: 100, ConcurrentRequests: 1}},
		Messages: []domain.Message{{Role: domain.User, Content: []domain.ContentBlock{{Type: "text", Text: "secret"}}}}}
}

func check(t *testing.T, w *world, want ...string) {
	t.Helper()
	if got := strings.Join(w.events, ", "); got != strings.Join(want, ", ") {
		t.Errorf("got  %s\nwant %s", got, strings.Join(want, ", "))
	}
}

const acquired = "acquire a r 12 1m2s"

var used = domain.Usage{Source: domain.Reported, Input: 3, Output: 4, Total: 7}

func TestComplete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &world{attempts: []domain.Attempt{{ID: "1", Outcome: "rate_limit"}, {ID: "2", Outcome: domain.OutcomeCompleted, Usage: used}}}
		g, logs := gate(w)
		start := time.Now()
		if resp, err := g.Complete(t.Context(), request()); err != nil || resp.Model != "p/x" {
			t.Fatal(resp, err)
		}
		if time.Since(start) != 0 {
			t.Error("the answer waited for its record")
		}
		g.Close()
		check(t, w, acquired, "complete", "settle a r 5")
		if len(w.records) != 1 {
			t.Fatalf("%d records", len(w.records))
		}
		if r := w.records[0]; r.ID != "r" || r.ProjectID != "a" || r.KeyID != "k" || r.RequestedModel != "fast" || r.Outcome != "completed" || r.Stream || len(r.Attempts) != 2 || !r.Started.Equal(start) {
			t.Errorf("recorded %+v", r)
		}
		if logs.Len() != 0 {
			t.Errorf("logged %s", logs)
		}
	})
}

// TestRefused covers requests that must never reach a provider.
func TestRefused(t *testing.T) {
	limit := &domain.LimitError{Limit: "tokens", RetryAfter: time.Second}
	for name, tc := range map[string]struct {
		world  world
		change func(*domain.Request)
		want   error
		asked  bool
	}{
		"over a limit":     {world{acquireErr: limit}, nil, limit, true},
		"Redis fails":      {world{acquireErr: errors.New("refused")}, nil, domain.ErrStateUnavailable, true},
		"Redis hangs":      {world{slow: time.Hour}, nil, domain.ErrStateUnavailable, true},
		"no project":       {world{}, func(r *domain.Request) { r.Caller = nil }, domain.ErrStateUnavailable, false},
		"invalid":          {world{}, func(r *domain.Request) { r.Messages = nil }, domain.ErrMessages, false},
		"larger than ever": {world{}, func(r *domain.Request) { *r.MaxTokens = 99 }, domain.ErrTokenLimit, false},
	} {
		for _, streamed := range []bool{false, true} {
			t.Run(fmt.Sprint(name, " ", streamed), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					w := tc.world
					g, _ := gate(&w)
					r := request()
					if tc.change != nil {
						tc.change(&r)
					}
					start := time.Now()
					var err error
					if streamed {
						_, _, err = g.Stream(t.Context(), r)
					} else {
						_, err = g.Complete(t.Context(), r)
					}
					if !errors.Is(err, tc.want) || errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("got %v, want %v", err, tc.want)
					}
					if time.Since(start) > limitTimeout {
						t.Errorf("took %v", time.Since(start))
					}
					g.Close()
					if tc.asked != (len(w.events) == 1) || len(w.events) > 1 || len(w.records) != 0 {
						t.Errorf("events %q, records %+v", w.events, w.records)
					}
				})
			})
		}
	}
	synctest.Test(t, func(t *testing.T) { // The client's own deadline or departure stays recognizable.
		w := world{slow: time.Hour}
		g, _ := gate(&w)
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		if _, err := g.Complete(ctx, request()); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, domain.ErrStateUnavailable) {
			t.Error(err)
		}
	})
}

func TestFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Invalid for every model: nothing is charged or recorded.
		w := &world{err: domain.ErrModelNotFound}
		g, _ := gate(w)
		if _, err := g.Complete(t.Context(), request()); err != domain.ErrModelNotFound {
			t.Error(err)
		}
		g.Close()
		check(t, w, acquired, "complete", "settle a r 12")
		if len(w.records) != 0 {
			t.Errorf("recorded %+v", w.records)
		}

		// The client has left, and neither store works.
		w = &world{err: context.Canceled, attempts: []domain.Attempt{{Outcome: domain.OutcomeCancelled}}, settleErr: errors.New("no Redis"), recordErr: errors.New("no PostgreSQL")}
		g, logs := gate(w)
		ctx, cancel := context.WithCancel(t.Context())
		w.leave = cancel
		g.Complete(ctx, request())
		g.Close()
		if w.settleCtx != nil || !strings.Contains(logs.String(), "limits not settled") || !strings.Contains(logs.String(), "request not recorded") || strings.Contains(logs.String(), "secret") {
			t.Errorf("settled with %v, logged %s", w.settleCtx, logs)
		}

		w = &world{aborts: true}
		g, _ = gate(w)
		func() {
			defer func() { recover() }()
			g.Complete(t.Context(), request())
		}()
		g.Close()
		check(t, w, acquired, "complete", "settle a r 12")
		if len(w.records) != 1 || w.records[0].Outcome != domain.OutcomeUnclassified {
			t.Errorf("recorded %+v", w.records)
		}
	})
}

func TestStream(t *testing.T) {
	text := domain.StreamEvent{Text: "hi"}
	finish := domain.StreamEvent{Finish: &domain.Finish{Reason: domain.Stop, Usage: used}}
	unavailable := &domain.ProviderError{Kind: domain.Unavailable}
	for name, tc := range map[string]struct {
		world   world
		reads   int
		before  string // Last event before the stream is closed.
		settled string
		outcome string
	}{
		"complete": {world{stream: []domain.StreamEvent{text, finish}, attempts: []domain.Attempt{{Usage: used}}}, 3, "settle a r 5", "settle a r 5", "completed"},
		"unread":   {world{stream: []domain.StreamEvent{text, finish}, attempts: []domain.Attempt{{Outcome: "cancelled"}}}, 1, "stream", "settle a r 0", "cancelled"},
		"broken":   {world{stream: []domain.StreamEvent{text}, err: unavailable, attempts: []domain.Attempt{{Outcome: "unavailable", Streamed: 2}}}, 2, "settle a r 0", "settle a r 0", "unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := tc.world
				g, _ := gate(&w)
				r := request()
				r.Stream = true
				model, s, err := g.Stream(t.Context(), r)
				if err != nil || model != "p/x" {
					t.Fatal(model, err)
				}
				for range tc.reads {
					s.Next()
				}
				if last := w.events[len(w.events)-1]; last != tc.before {
					t.Errorf("before closing: %q", w.events)
				}
				s.Close()
				g.Close()
				if n := strings.Count(strings.Join(w.events, ","), "settle"); n != 1 || !strings.Contains(strings.Join(w.events, ","), tc.settled) {
					t.Errorf("events %q", w.events)
				}
				if len(w.records) != 1 || w.records[0].Outcome != tc.outcome || !w.records[0].Stream || len(w.records[0].Attempts) != 1 {
					t.Errorf("recorded %+v", w.records)
				}
			})
		})
	}
	synctest.Test(t, func(t *testing.T) {
		w := &world{err: unavailable}
		g, _ := gate(w)
		if _, _, err := g.Stream(t.Context(), request()); err != unavailable {
			t.Error(err)
		}
		g.Close()
		check(t, w, acquired, "stream", "settle a r 12")
	})
}

func TestClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &world{stream: []domain.StreamEvent{{Text: "hi"}}}
		g, logs := gate(w)
		_, s, err := g.Stream(t.Context(), request())
		if err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(2*time.Second, func() { s.Close() })
		start := time.Now()
		g.Close()
		if d := time.Since(start); d != 3*time.Second || len(w.records) != 1 { // Recording takes one more.
			t.Errorf("closed after %v with %d records", d, len(w.records))
		}
		if _, err := g.Complete(t.Context(), request()); !errors.Is(err, domain.ErrStateUnavailable) || len(w.records) != 1 {
			t.Errorf("after closing: %v", err)
		}
		if logs.Len() != 0 {
			t.Errorf("logged %s", logs)
		}
	})
	synctest.Test(t, func(t *testing.T) { // A request that never ends cannot hold it up.
		g, logs := gate(&world{})
		_, s, err := g.Stream(t.Context(), request())
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		g.Close()
		if time.Since(start) != closeTimeout || !strings.Contains(logs.String(), "still running") {
			t.Errorf("closed after %v, logged %s", time.Since(start), logs)
		}
		s.Close()
		g.Close() // Waits for the record.
	})
}

func TestEstimate(t *testing.T) {
	number := func(n int) *int { return &n }
	long := []domain.Message{{Content: []domain.ContentBlock{{Text: strings.Repeat("x", 400)}}}}
	for name, tc := range map[string]struct {
		req   domain.Request
		limit int
		want  int
	}{
		"with a limit":       {domain.Request{Messages: long, MaxTokens: number(50)}, 1000, 150},
		"just fits":          {domain.Request{Messages: long, MaxTokens: number(900)}, 1000, 1000},
		"too much output":    {domain.Request{Messages: long, MaxTokens: number(901)}, 1000, 0},
		"overflow":           {domain.Request{Messages: long, MaxTokens: number(math.MaxInt)}, 1000, 0},
		"without a limit":    {domain.Request{Messages: long}, 5000, 1100},
		"small project":      {domain.Request{Messages: long}, 500, 500},
		"too long a prompt":  {domain.Request{Messages: long}, 99, 0},
		"tools and calls":    {domain.Request{MaxTokens: number(1), Tools: []domain.ToolDefinition{{Name: "abcd", Description: "abcd", Parameters: []byte("{}  ")}}, Messages: []domain.Message{{ToolCalls: []domain.ToolCall{{Name: "abcd", Arguments: "abcde"}}}}}, 1000, 7},
		"provider data free": {domain.Request{MaxTokens: number(1), Messages: []domain.Message{{ProviderData: &domain.ProviderData{Data: []byte(strings.Repeat("x", 4000))}}}}, 1000, 1},
	} {
		_, got, err := estimate(tc.req, tc.limit)
		if got != tc.want || (err != nil) != (tc.want == 0) {
			t.Errorf("%s: %d, %v; want %d", name, got, err, tc.want)
		}
	}
}

func TestTokensUsed(t *testing.T) {
	for outcome, want := range map[string]int{
		"rate_limit": 0, "unavailable": 0, "authentication": 0, "forbidden": 0, "quota_exhausted": 0, "rejected": 0, "request": 0,
		"timeout": 9, "upstream_error": 9, "unclassified": 9, "cancelled": 9, "deadline": 9, "completed": 9,
	} {
		if got := tokensUsed(domain.Attempt{Outcome: outcome}, 2, 9); got != want {
			t.Errorf("%s without usage: %d, want %d", outcome, got, want)
		}
		if got := tokensUsed(domain.Attempt{Outcome: outcome, Usage: used, Streamed: 400}, 2, 9); got != 7 {
			t.Errorf("%s with usage: %d", outcome, got)
		}
		// Output shows that the provider did some work, whatever went wrong.
		for bytes, want := range map[int]int{4: 9, 400: 102} {
			if got := tokensUsed(domain.Attempt{Outcome: outcome, Streamed: bytes}, 2, 9); got != want {
				t.Errorf("%s after %d bytes: %d, want %d", outcome, bytes, got, want)
			}
		}
	}
}
