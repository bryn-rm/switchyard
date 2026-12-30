package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
	"github.com/bryn-rm/switchyard/internal/wait"
)

// script answers calls to one model in turn. Its last step repeats.
type script []step

type step struct {
	err   error         // Nil succeeds.
	after time.Duration // Before the first event or the response.
	late  bool          // A stream fails only after its first event.
	odd   bool          // Ends for an unknown reason, a stream at once or late.
	do    func()        // Runs first.
}

// scripted plays scripts and records every call.
type scripted struct {
	id      string
	scripts map[string]script
	caps    map[string]domain.Capabilities

	mu    sync.Mutex
	calls []domain.Request
	times []time.Duration
	start time.Time
}

func (p *scripted) ID() string { return p.id }

func (p *scripted) Model(string) (domain.Model, error) { panic("not used") }

func (p *scripted) next(r domain.Request) step {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, r)
	p.times = append(p.times, time.Since(p.start))
	steps := p.scripts[r.Model.ID]
	if len(steps) > 1 {
		p.scripts[r.Model.ID] = steps[1:]
	}
	if steps[0].do != nil {
		steps[0].do()
	}
	return steps[0]
}

func (p *scripted) Complete(ctx context.Context, r domain.Request) (*domain.Response, error) {
	s := p.next(r)
	if err := wait.For(ctx, s.after); err != nil {
		return nil, err
	}
	if s.err != nil {
		return nil, s.err
	}
	resp := &domain.Response{Model: r.Model.ID}
	if s.odd {
		resp.Choices, resp.Usage = []domain.Choice{{FinishReason: domain.Unknown}}, oddUsage
	}
	return resp, nil
}

var oddUsage = domain.Usage{Input: 7, Output: 8, Total: 15, Source: domain.Reported}

func (p *scripted) Stream(ctx context.Context, r domain.Request) (domain.Stream, error) {
	s := p.next(r)
	if s.err != nil && !s.late && s.after == 0 {
		return nil, s.err
	}
	return &scriptedStream{ctx: ctx, step: s}, nil
}

type scriptedStream struct {
	ctx  context.Context
	step step
	n    int
}

func (s *scriptedStream) Next() (domain.StreamEvent, error) {
	s.n++
	switch {
	case s.n == 1:
		if err := wait.For(s.ctx, s.step.after); err != nil {
			return domain.StreamEvent{}, err
		}
		if s.step.err != nil && !s.step.late {
			return domain.StreamEvent{}, s.step.err
		}
		if s.step.odd && !s.step.late {
			return domain.StreamEvent{Finish: &domain.Finish{Reason: domain.Unknown, Usage: oddUsage}}, nil
		}
		return domain.StreamEvent{Text: "a"}, nil
	case s.step.odd:
		return domain.StreamEvent{Finish: &domain.Finish{Reason: domain.Unknown, Usage: oddUsage}}, nil
	case s.step.err != nil:
		return domain.StreamEvent{}, s.step.err
	case s.n == 2:
		return domain.StreamEvent{Finish: &domain.Finish{Reason: domain.Stop}}, nil
	}
	return domain.StreamEvent{}, io.EOF
}

func (s *scriptedStream) Close() error { return nil }

// chain resolves every name to the listed models. IDs are provider/model.
type chain struct {
	p   *scripted
	ids []string
}

func (c chain) Resolve(name string) ([]providers.Candidate, error) {
	ids := c.ids
	if strings.Contains(name, "/") {
		ids = []string{name}
	}
	var out []providers.Candidate
	for _, id := range ids {
		provider, upstream, _ := strings.Cut(id, "/")
		caps, ok := c.p.caps[id]
		if !ok {
			caps = domain.Capabilities{ContextWindow: 100, MaxOutputTokens: 100, Text: true, Streaming: true}
		}
		out = append(out, providers.Candidate{Provider: c.p, Model: domain.Model{ID: id, Provider: provider, Upstream: upstream, Capabilities: caps}})
	}
	return out, nil
}

func scenario(attempts int, scripts map[string]script, ids ...string) (*Executor, *scripted, *bytes.Buffer) {
	logs := &bytes.Buffer{}
	p := &scripted{scripts: scripts, start: time.Now()}
	return New(chain{p, ids}, slog.New(slog.NewJSONHandler(logs, nil)), Options{MaxAttempts: attempts, AttemptTimeout: 10 * time.Second}), p, logs
}

// ask makes one request and returns the model that answered.
func ask(ctx context.Context, e *Executor, name string, streamed bool) (string, error) {
	r := request()
	r.RequestedModel = name
	if !streamed {
		resp, err := e.Complete(ctx, r)
		if err != nil {
			return "", err
		}
		return resp.Model, nil
	}
	model, s, err := e.Stream(ctx, r)
	if err != nil {
		return "", err
	}
	defer s.Close()
	for {
		if _, err := s.Next(); err == io.EOF {
			return model, nil
		} else if err != nil {
			return model, err
		}
	}
}

func fault(kind domain.ErrorKind) *domain.ProviderError {
	return &domain.ProviderError{Kind: kind, Retryable: kind == domain.Unavailable || kind == domain.RateLimited || kind == domain.Timeout}
}

func called(p *scripted) string {
	var ids []string
	for _, r := range p.calls {
		ids = append(ids, r.Model.ID)
	}
	return strings.Join(ids, " ")
}

var ok = step{}

func TestRetryAndFallback(t *testing.T) {
	down, limited := step{err: fault(domain.Unavailable)}, step{err: fault(domain.RateLimited)}
	after := func(d time.Duration) step {
		return step{err: &domain.ProviderError{Kind: domain.RateLimited, Retryable: true, RetryAfter: d}}
	}
	single, pair, triple := []string{"p/a"}, []string{"p/a", "q/b"}, []string{"p/a", "q/b", "r/c"}
	for name, tc := range map[string]struct {
		chain  []string
		script map[string]script
		calls  string
		model  string // Empty when the request fails.
		want   error
	}{
		"first try":                {pair, map[string]script{"p/a": {ok}}, "p/a", "p/a", nil},
		"retry succeeds":           {single, map[string]script{"p/a": {down, limited, ok}}, "p/a p/a p/a", "p/a", nil},
		"attempts run out":         {single, map[string]script{"p/a": {down}}, "p/a p/a p/a", "", down.err},
		"one is kept for the last": {pair, map[string]script{"p/a": {down}, "q/b": {ok}}, "p/a p/a q/b", "q/b", nil},
		"no spare ones":            {triple, map[string]script{"p/a": {down}, "q/b": {down}, "r/c": {ok}}, "p/a q/b r/c", "r/c", nil},
		"last error wins":          {triple, map[string]script{"p/a": {down}, "q/b": {down}, "r/c": {limited}}, "p/a q/b r/c", "", limited.err},
		"rejected key":             {pair, map[string]script{"p/a": {{err: fault(domain.AuthFailed)}}, "q/b": {ok}}, "p/a q/b", "q/b", nil},
		"account of two models":    {[]string{"p/a", "p/b", "q/c"}, map[string]script{"p/a": {{err: fault(domain.QuotaExhausted)}}, "q/c": {ok}}, "p/a q/c", "q/c", nil},
		"forbidden model":          {[]string{"p/a", "p/b"}, map[string]script{"p/a": {{err: fault(domain.Forbidden)}}, "p/b": {ok}}, "p/a p/b", "p/b", nil},
		"malformed answer":         {pair, map[string]script{"p/a": {{err: fault(domain.UpstreamFailure)}}, "q/b": {ok}}, "p/a q/b", "q/b", nil},
		"malformed alone":          {single, map[string]script{"p/a": {{err: fault(domain.UpstreamFailure)}}}, "p/a", "", fault(domain.UpstreamFailure)},
		"unknown outcome":          {pair, map[string]script{"p/a": {{odd: true}}, "q/b": {ok}}, "p/a q/b", "q/b", nil},
		"rejected request":         {pair, map[string]script{"p/a": {{err: fault(domain.Rejected)}}}, "p/a", "", fault(domain.Rejected)},
		"too long for one":         {pair, map[string]script{"p/a": {{err: domain.ErrContextLength}}, "q/b": {ok}}, "p/a q/b", "q/b", nil},
		"too long for both":        {pair, map[string]script{"p/a": {{err: domain.ErrContextLength}}, "q/b": {{err: domain.ErrModelNotFound}}}, "p/a q/b", "", domain.ErrContextLength},
		"outage over request":      {pair, map[string]script{"p/a": {down}, "q/b": {{err: domain.ErrContextLength}}}, "p/a p/a q/b", "", down.err},
		"waits when told":          {single, map[string]script{"p/a": {after(3 * time.Second), ok}}, "p/a p/a", "p/a", nil},
		"told to wait too long":    {single, map[string]script{"p/a": {after(20 * time.Second), ok}}, "p/a", "", after(20 * time.Second).err},
		"other model is sooner":    {pair, map[string]script{"p/a": {after(3 * time.Second), ok}, "q/b": {ok}}, "p/a q/b", "q/b", nil},
	} {
		for _, streamed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, stream %v", name, streamed), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					scripts := map[string]script{}
					for id, s := range tc.script {
						scripts[id] = s
					}
					e, p, logs := scenario(3, scripts, tc.chain...)
					model, err := ask(t.Context(), e, "alias", streamed)
					if model != tc.model || !reflect.DeepEqual(err, tc.want) || called(p) != tc.calls {
						t.Errorf("got %q, %v after %q", model, err, called(p))
					}
					ids := map[string]bool{}
					for _, r := range p.calls {
						ids[r.AttemptID] = true
					}
					if n := strings.Count(logs.String(), `"msg":"attempt `); n != len(p.calls) || len(ids) != n {
						t.Errorf("%d calls, %d attempt IDs, logs %s", len(p.calls), len(ids), logs)
					}
				})
			})
		}
	}
}

func TestExactModelIsNeverReplaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, p, _ := scenario(3, map[string]script{"p/a": {{err: fault(domain.Unavailable)}}, "q/b": {ok}}, "p/a", "q/b")
		if _, err := ask(t.Context(), e, "p/a", false); err == nil || called(p) != "p/a p/a p/a" {
			t.Errorf("got %v after %q", err, called(p))
		}
	})
}

func TestBackoff(t *testing.T) {
	for range 50 {
		for retry, most := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, maxDelay, maxDelay} {
			if d := backoff(retry); d < most/2 || d > most {
				t.Fatalf("retry %d after %v", retry, d)
			}
		}
	}
	synctest.Test(t, func(t *testing.T) {
		e, p, _ := scenario(3, map[string]script{"p/a": {{err: fault(domain.Unavailable)}}})
		ask(t.Context(), e, "p/a", false)
		if a, b := p.times[1]-p.times[0], p.times[2]-p.times[1]; a < 250*time.Millisecond || a > 500*time.Millisecond || b < 500*time.Millisecond || b > time.Second {
			t.Errorf("waited %v and %v", a, b)
		}
	})
}

func TestDeadlines(t *testing.T) {
	hang := step{after: time.Hour}
	for _, streamed := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			// A hung model leaves time for the next one, which has no limit of
			// its own, since nothing could follow it.
			e, p, logs := scenario(3, map[string]script{"p/a": {hang}, "q/b": {{after: 40 * time.Second}}}, "p/a", "q/b")
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			model, err := ask(ctx, e, "alias", streamed)
			if model != "q/b" || err != nil || called(p) != "p/a q/b" || p.times[1] != 10*time.Second || !strings.Contains(logs.String(), `"error_kind":"timeout"`) {
				t.Errorf("stream %v: got %q, %v, calls %v, logs %s", streamed, model, err, p.times, logs)
			}
		})
		synctest.Test(t, func(t *testing.T) {
			e, p, _ := scenario(3, map[string]script{"p/a": {hang}})
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			start := time.Now()
			if _, err := ask(ctx, e, "p/a", streamed); err != context.DeadlineExceeded || time.Since(start) != time.Minute || len(p.calls) != 1 {
				t.Errorf("alone, stream %v: %v after %v and %d calls", streamed, err, time.Since(start), len(p.calls))
			}
		})
		synctest.Test(t, func(t *testing.T) {
			// Nor does the last attempt have one when no more are allowed.
			e, _, _ := scenario(1, map[string]script{"p/a": {{after: 40 * time.Second}}}, "p/a", "q/b")
			if model, err := ask(t.Context(), e, "alias", streamed); model != "p/a" || err != nil {
				t.Errorf("single attempt, stream %v: got %q, %v", streamed, model, err)
			}
		})
		synctest.Test(t, func(t *testing.T) {
			// The client leaves just as the provider fails for another reason.
			ctx, cancel := context.WithCancel(t.Context())
			e, p, _ := scenario(3, map[string]script{"p/a": {{err: fault(domain.AuthFailed), do: cancel}}, "q/b": {ok}}, "p/a", "q/b")
			if _, err := ask(ctx, e, "alias", streamed); err == nil || called(p) != "p/a" {
				t.Errorf("client gone, stream %v: %v after %q", streamed, err, called(p))
			}
		})
		synctest.Test(t, func(t *testing.T) {
			// No retry is started that the deadline would cut off at once.
			e, p, _ := scenario(3, map[string]script{"p/a": {{err: fault(domain.Unavailable)}}})
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			if _, err := ask(ctx, e, "p/a", streamed); !reflect.DeepEqual(err, error(fault(domain.Unavailable))) || len(p.calls) != 1 {
				t.Errorf("short, stream %v: %v after %d calls", streamed, err, len(p.calls))
			}
		})
		synctest.Test(t, func(t *testing.T) {
			e, p, _ := scenario(3, map[string]script{"p/a": {{err: fault(domain.Unavailable)}}, "q/b": {ok}}, "p/a", "q/b")
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(100*time.Millisecond, cancel) // While waiting to retry.
			start := time.Now()
			if _, err := ask(ctx, e, "alias", streamed); err != context.Canceled || len(p.calls) != 1 || time.Since(start) != 100*time.Millisecond {
				t.Errorf("cancelled, stream %v: %v after %d calls", streamed, err, len(p.calls))
			}
		})
	}
}

// A slow answer that has started is no longer subject to the attempt timeout,
// and one that breaks after its first event cannot be replaced.
func TestStartedStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, p, _ := scenario(3, map[string]script{"p/a": {{err: fault(domain.Unavailable), late: true}}, "q/b": {ok}}, "p/a", "q/b")
		model, err := ask(t.Context(), e, "alias", true)
		if model != "p/a" || !reflect.DeepEqual(err, error(fault(domain.Unavailable))) || called(p) != "p/a" {
			t.Errorf("broken: got %q, %v after %q", model, err, called(p))
		}
	})
	synctest.Test(t, func(t *testing.T) {
		e, _, _ := scenario(3, map[string]script{"p/a": {ok}}, "p/a", "q/b")
		r := request()
		_, s, err := e.Stream(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		attempt := s.(*stream).attempt.ctx
		if attempt.Err() != nil {
			t.Error("cut off after its first event")
		}
		if s.Close(); attempt.Err() == nil {
			t.Error("still running after Close")
		}
	})
}

// The answer cannot be delivered, but its tokens have been used.
func TestUnknownOutcome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, s := range []step{{odd: true}, {odd: true, late: true}} {
			for _, streamed := range []bool{false, true} {
				e, _, logs := scenario(1, map[string]script{"p/a": {s}})
				_, err := ask(t.Context(), e, "p/a", streamed)
				if !reflect.DeepEqual(err, error(fault(domain.UpstreamFailure))) || !strings.Contains(logs.String(), `"msg":"attempt failed"`) || !strings.Contains(logs.String(), `"output_tokens":8`) {
					t.Errorf("late %v, stream %v: %v, logs %s", s.late, streamed, err, logs)
				}
			}
		}
	})
}

// Hanging models must leave time for the ones after them.
func TestTimeIsShared(t *testing.T) {
	hang := step{after: time.Hour}
	for _, tc := range []struct {
		request time.Duration
		chain   []string
		want    []time.Duration // When each model is called.
	}{
		{time.Minute, []string{"p/a", "r/c"}, []time.Duration{0, 10 * time.Second}},
		{12 * time.Second, []string{"p/a", "r/c"}, []time.Duration{0, 6 * time.Second}},
		{12 * time.Second, []string{"p/a", "q/b", "r/c"}, []time.Duration{0, 4 * time.Second, 8 * time.Second}},
	} {
		for _, streamed := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				e, p, _ := scenario(3, map[string]script{"p/a": {hang}, "q/b": {hang}, "r/c": {{after: 3 * time.Second}}}, tc.chain...)
				ctx, cancel := context.WithTimeout(t.Context(), tc.request)
				defer cancel()
				if model, err := ask(ctx, e, "alias", streamed); model != "r/c" || err != nil || !reflect.DeepEqual(p.times, tc.want) {
					t.Errorf("%v in %v, stream %v: got %q, %v, calls at %v", tc.chain, tc.request, streamed, model, err, p.times)
				}
			})
		}
	}
}

func TestIneligibleModels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, p, logs := scenario(3, map[string]script{"q/b": {ok}, "p/a": {ok}}, "p/a", "q/b")
		p.caps = map[string]domain.Capabilities{"q/b": {ContextWindow: 100, MaxOutputTokens: 100, Text: true, Tools: true}}
		r := request()
		r.Tools = []domain.ToolDefinition{{Name: "f"}}
		if resp, err := e.Complete(t.Context(), r); err != nil || resp.Model != "q/b" || called(p) != "q/b" {
			t.Errorf("got %+v, %v", resp, err)
		}
		for _, want := range []string{`"msg":"model skipped"`, `"reason":"ineligible"`, `"trigger":"fallback","after":"ineligible"`} {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("logs lack %s: %s", want, logs)
			}
		}
		r.Tools[0].Strict = true
		if _, err := e.Complete(t.Context(), r); err != domain.ErrUnsupported || len(p.calls) != 1 {
			t.Errorf("no eligible model: %v after %d calls", err, len(p.calls))
		}
	})
}

// Each attempt starts from the client's request, so one provider's state never
// reaches another and is still there for its own.
func TestProviderDataPerAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, p, _ := scenario(3, map[string]script{"p/a": {{err: fault(domain.AuthFailed)}}, "q/b": {ok}}, "p/a", "q/b")
		r := request()
		for _, provider := range []string{"p", "q"} {
			m := r.Messages[0]
			m.Role, m.ProviderData = domain.Assistant, &domain.ProviderData{Provider: provider, Data: []byte("1")}
			r.Messages = append(r.Messages, m)
		}
		if _, err := e.Complete(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		for i, call := range p.calls {
			if (call.Messages[1].ProviderData != nil) != (i == 0) || (call.Messages[2].ProviderData != nil) != (i == 1) {
				t.Errorf("attempt %d: %+v", i, call.Messages)
			}
		}
	})
}

func TestAttemptRecords(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _, logs := scenario(3, map[string]script{"p/a": {{err: fault(domain.RateLimited)}}, "q/b": {ok}}, "p/a", "q/b")
		if _, err := ask(t.Context(), e, "alias", false); err != nil {
			t.Fatal(err)
		}
		var got []string
		for line := range strings.Lines(logs.String()) {
			var l map[string]any
			if err := json.Unmarshal([]byte(line), &l); err != nil {
				t.Fatal(err)
			}
			got = append(got, fmt.Sprint(l["msg"], " ", l["model"], " ", l["attempt"], " ", l["trigger"], " ", l["after"], " ", l["request_id"]))
		}
		want := []string{"attempt failed p/a 1 initial <nil> req", "attempt failed p/a 2 retry rate_limit req", "attempt completed q/b 3 fallback rate_limit req"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %q", got)
		}
	})
}

func TestBreaker(t *testing.T) {
	down := step{err: fault(domain.Unavailable)}
	fail := func(t *testing.T, e *Executor, name string, n int) {
		t.Helper()
		for range n {
			if _, err := ask(t.Context(), e, name, false); err == nil {
				t.Fatal("no failure")
			}
		}
	}
	synctest.Test(t, func(t *testing.T) { // Pause, failed trial, recovery.
		e, p, logs := scenario(1, map[string]script{"p/a": {down}, "p/b": {ok}})
		fail(t, e, "p/a", failureLimit)
		_, err := ask(t.Context(), e, "p/a", false)
		var pe *domain.ProviderError
		if !errors.As(err, &pe) || pe.Kind != domain.Unavailable || pe.RetryAfter != pauseTime || len(p.calls) != failureLimit {
			t.Fatalf("paused: %+v after %d calls", err, len(p.calls))
		}
		if _, err := ask(t.Context(), e, "p/b", false); err != nil {
			t.Errorf("another model of the provider: %v", err)
		}
		p.calls = nil
		time.Sleep(pauseTime)
		fail(t, e, "p/a", 2)
		if len(p.calls) != 1 {
			t.Errorf("%d calls after a failed trial", len(p.calls))
		}
		p.scripts["p/a"] = script{ok, down}
		time.Sleep(pauseTime)
		if _, err := ask(t.Context(), e, "p/a", true); err != nil {
			t.Fatalf("trial: %v", err)
		}
		p.calls = nil
		fail(t, e, "p/a", failureLimit-1) // Counting starts again.
		if len(p.calls) != failureLimit-1 || strings.Count(logs.String(), `"msg":"model paused"`) != 2 || strings.Count(logs.String(), `"msg":"model recovered"`) != 1 {
			t.Errorf("%d calls, logs %s", len(p.calls), logs)
		}
	})
	synctest.Test(t, func(t *testing.T) { // Only failures in a row count.
		e, p, _ := scenario(1, map[string]script{"p/a": {down, down, down, down, ok, down, down, down, down, ok}})
		for range 10 {
			ask(t.Context(), e, "p/a", false)
		}
		if len(p.calls) != 10 {
			t.Errorf("%d calls", len(p.calls))
		}
	})
	synctest.Test(t, func(t *testing.T) { // A rejected key stops all models.
		e, p, logs := scenario(1, map[string]script{"p/a": {{err: fault(domain.AuthFailed)}}, "p/b": {ok}, "q/c": {ok}})
		fail(t, e, "p/a", 1)
		fail(t, e, "p/b", 1)
		if _, err := ask(t.Context(), e, "q/c", false); err != nil || called(p) != "p/a q/c" {
			t.Errorf("got %v after %q", err, called(p))
		}
		time.Sleep(pauseTime)
		if _, err := ask(t.Context(), e, "p/b", false); err != nil || !strings.Contains(logs.String(), `"msg":"provider recovered","provider":"p"`) {
			t.Errorf("recovery: %v, logs %s", err, logs)
		}
	})
	synctest.Test(t, func(t *testing.T) { // These say nothing about health.
		e, p, _ := scenario(1, map[string]script{
			"p/a": {{err: fault(domain.Rejected)}}, "p/b": {{err: domain.ErrContextLength}}, "p/c": {{after: time.Hour}}, "p/d": {ok},
		})
		fail(t, e, "p/a", 2*failureLimit)
		fail(t, e, "p/b", 2*failureLimit)
		for range 2 * failureLimit {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second) // Too short to judge by.
			ask(ctx, e, "p/c", false)
			cancel()
			ctx, cancel = context.WithCancel(t.Context())
			time.AfterFunc(time.Minute, cancel)
			ask(ctx, e, "p/c", false)
			r := request()
			r.RequestedModel = "p/d"
			_, s, err := e.Stream(t.Context(), r)
			if err != nil {
				t.Fatal(err)
			}
			s.Close() // Abandoned.
		}
		if len(p.calls) != 10*failureLimit {
			t.Errorf("%d calls", len(p.calls))
		}
	})
	synctest.Test(t, func(t *testing.T) { // A model that never answers does.
		e, p, _ := scenario(1, map[string]script{"p/a": {{after: time.Hour}}})
		for range 2 * failureLimit {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			ask(ctx, e, "p/a", false)
			cancel()
		}
		// A minute outlasts the pause, so only the count of failures tells.
		if b, _ := e.health.breakers(domain.Model{ID: "p/a", Provider: "p"}); !b.paused {
			t.Errorf("still open after %d calls", len(p.calls))
		}
	})
	synctest.Test(t, func(t *testing.T) { // The chain goes around a pause.
		e, p, logs := scenario(1, map[string]script{"p/a": {down}, "q/b": {ok}}, "p/a", "q/b")
		fail(t, e, "p/a", failureLimit)
		p.calls = nil
		if model, err := ask(t.Context(), e, "alias", false); err != nil || model != "q/b" || called(p) != "q/b" || !strings.Contains(logs.String(), `"reason":"paused"`) {
			t.Errorf("got %q, %v after %q", model, err, called(p))
		}
	})
}

// A model that is cut off to try a fallback may only be slow.
func TestSlowModelIsNotPaused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, p, _ := scenario(3, map[string]script{"p/a": {{after: 40 * time.Second}}, "q/b": {ok}}, "p/a", "q/b")
		for range 2 * failureLimit {
			if model, err := ask(t.Context(), e, "alias", false); model != "q/b" || err != nil {
				t.Fatalf("got %q, %v", model, err)
			}
		}
		if model, err := ask(t.Context(), e, "p/a", false); model != "p/a" || err != nil {
			t.Errorf("by its ID: got %q, %v", model, err)
		}

		// After real failures, a trial that is cut off starts another pause.
		p.scripts["p/a"] = script{{err: fault(domain.Forbidden)}, {after: time.Hour}}
		ask(t.Context(), e, "alias", false)
		time.Sleep(pauseTime)
		p.calls = nil
		for range 2 {
			ask(t.Context(), e, "alias", false)
		}
		if called(p) != "p/a q/b q/b" {
			t.Errorf("calls after the trial: %q", called(p))
		}
	})
}

// There is no point in waiting to retry a model that has just been paused.
func TestNoWaitForPausedModel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, p, _ := scenario(failureLimit+1, map[string]script{"p/a": {{err: fault(domain.Unavailable)}}})
		start := time.Now()
		_, err := ask(t.Context(), e, "p/a", false)
		if last := p.times[len(p.times)-1]; err == nil || len(p.calls) != failureLimit || time.Since(start) != last {
			t.Errorf("%v after %d calls, returned %v after the last", err, len(p.calls), time.Since(start)-last)
		}
	})
}

func TestStreamedTrial(t *testing.T) {
	down := step{err: fault(domain.Unavailable)}
	synctest.Test(t, func(t *testing.T) { // Its first event ends the pause.
		e, _, logs := scenario(1, map[string]script{"p/a": {{err: fault(domain.AuthFailed)}, ok}, "p/b": {ok}})
		ask(t.Context(), e, "p/a", false)
		time.Sleep(pauseTime)
		r := request()
		r.RequestedModel = "p/a"
		_, s, err := e.Stream(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ask(t.Context(), e, "p/b", false); err != nil {
			t.Errorf("while the trial streams: %v", err)
		}
		for err == nil {
			_, err = s.Next()
		}
		s.Close()
		if n := strings.Count(logs.String(), `"msg":"provider recovered"`); n != 1 {
			t.Errorf("recovered %d times: %s", n, logs)
		}
	})
	synctest.Test(t, func(t *testing.T) { // Breaking later still counts.
		late := step{err: fault(domain.Unavailable), late: true}
		e, p, _ := scenario(1, map[string]script{"p/a": {down, down, down, down, down, late}})
		for range failureLimit {
			ask(t.Context(), e, "p/a", true)
		}
		time.Sleep(pauseTime)
		p.calls = nil
		for range 2 * failureLimit {
			ask(t.Context(), e, "p/a", true)
		}
		if len(p.calls) != failureLimit {
			t.Errorf("%d broken streams before the next pause", len(p.calls))
		}
	})
}

// Some failures show that a rejected key has been replaced. None shows that an
// exhausted account has credit again.
func TestAcceptedKeyEndsPause(t *testing.T) {
	for _, tc := range []struct {
		cause, trial domain.ErrorKind
		ends         bool
	}{
		{domain.AuthFailed, domain.Rejected, true},
		{domain.AuthFailed, domain.Forbidden, true},
		{domain.AuthFailed, domain.RateLimited, true},
		{domain.AuthFailed, domain.Unavailable, false},
		{domain.QuotaExhausted, domain.Rejected, false},
		{domain.QuotaExhausted, domain.RateLimited, false},
	} {
		synctest.Test(t, func(t *testing.T) {
			e, _, logs := scenario(1, map[string]script{"p/a": {{err: fault(tc.cause)}, {err: fault(tc.trial)}}})
			ask(t.Context(), e, "p/a", false)
			time.Sleep(pauseTime)
			ask(t.Context(), e, "p/a", false)
			_, provider := e.health.breakers(domain.Model{ID: "p/a", Provider: "p"})
			if provider.paused == tc.ends || strings.Contains(logs.String(), `"msg":"provider recovered"`) != tc.ends || strings.Count(logs.String(), `"msg":"provider paused"`) != 1 {
				t.Errorf("%s, then %s: paused %v, logs %s", tc.cause, tc.trial, provider.paused, logs)
			}
		})
	}
}

// Many requests arrive together after a pause. Only one may try the model, and
// a result from before the pause must not end it.
func TestSingleTrial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, p, _ := scenario(1, map[string]script{"p/a": {{after: 20 * time.Second}, {err: fault(domain.Unavailable)}}})
		var wg sync.WaitGroup
		wg.Go(func() { ask(t.Context(), e, "p/a", false) }) // Succeeds during the pause.
		synctest.Wait()
		for range failureLimit {
			ask(t.Context(), e, "p/a", false)
		}
		wg.Wait()
		if _, err := ask(t.Context(), e, "p/a", false); err == nil || len(p.calls) != 1+failureLimit {
			t.Errorf("late success ended the pause: %v after %d calls", err, len(p.calls))
		}

		time.Sleep(pauseTime)
		p.calls, p.scripts["p/a"] = nil, script{{after: time.Second}}
		for range 20 {
			wg.Go(func() { ask(t.Context(), e, "p/a", false) })
		}
		wg.Wait()
		if len(p.calls) != 1 {
			t.Errorf("%d trials", len(p.calls))
		}
		if _, err := ask(t.Context(), e, "p/a", false); err != nil {
			t.Errorf("after recovery: %v", err)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		// A cancelled trial hands over at once. One that is lost, as in a
		// panic, holds the others back for one more pause at most.
		e, _, _ := scenario(1, map[string]script{"p/a": {ok}})
		m := domain.Model{ID: "p/a", Provider: "p"}
		p, _ := e.health.admit(m)
		e.health.settle(p, modelDown, domain.Forbidden)
		time.Sleep(pauseTime)
		p, err := e.health.admit(m)
		if err != nil || e.health.available(m) {
			t.Fatalf("no single trial: %v", err)
		}
		e.health.settle(p, inconclusive, "")
		if _, err = e.health.admit(m); err != nil {
			t.Errorf("after a cancelled trial: %v", err)
		}
		time.Sleep(pauseTime)
		if _, err := ask(t.Context(), e, "p/a", false); err != nil {
			t.Errorf("after a lost trial: %v", err)
		}
	})
}

func TestAttemptReports(t *testing.T) {
	for _, streamed := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			e, _, _ := scenario(3, map[string]script{"p/a": {{err: fault(domain.Unavailable)}, {err: errors.New("odd")}}, "q/b": {ok}}, "p/a", "q/b")
			var got []domain.Attempt
			r := request()
			r.Stream, r.OnAttempt = streamed, func(a domain.Attempt) { got = append(got, a) }
			if streamed {
				_, s, err := e.Stream(t.Context(), r)
				if err != nil {
					t.Fatal(err)
				}
				for err == nil {
					_, err = s.Next()
				}
				s.Close()
			} else if _, err := e.Complete(t.Context(), r); err != nil {
				t.Fatal(err)
			}
			want := []struct{ model, outcome string }{{"p/a", "unavailable"}, {"p/a", "unclassified"}, {"q/b", "completed"}}
			if len(got) != len(want) {
				t.Fatalf("stream %v: %+v", streamed, got)
			}
			ids := map[string]bool{}
			for i, a := range got {
				ids[a.ID] = true
				if a.Number != i+1 || a.Model != want[i].model || a.Provider != want[i].model[:1] || a.Outcome != want[i].outcome || a.Started.IsZero() || a.Finished.Before(a.Started) {
					t.Errorf("stream %v, attempt %d: %+v", streamed, i+1, a)
				}
			}
			bytes := 0
			if streamed {
				bytes = 1
			}
			if got[0].Streamed != 0 || got[2].Streamed != bytes {
				t.Errorf("stream %v: %d and %d bytes streamed", streamed, got[0].Streamed, got[2].Streamed)
			}
			if len(ids) != 3 || got[0].Usage.Source != domain.UsageUnknown {
				t.Errorf("stream %v: %+v", streamed, got)
			}
		})
	}
}
