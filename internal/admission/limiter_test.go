package admission

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/bryn-rm/switchyard/internal/domain"
)

func TestLimiterWithoutRedis(t *testing.T) {
	if _, err := OpenLimiter("redis://:hunter2@host:notaport"); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("invalid URL: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	l, err := OpenLimiter("redis://" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c := domain.Caller{ProjectID: "p", Limits: domain.Limits{RequestsPerMinute: 1, TokensPerMinute: 1, ConcurrentRequests: 1}}
	var over *domain.LimitError
	if err := l.Acquire(t.Context(), c, "r", 1, time.Minute); err == nil || errors.As(err, &over) {
		t.Errorf("acquire: %v", err)
	}
	if err := l.Settle(t.Context(), c, "r", 0); err == nil {
		t.Error("settled")
	}
	start := time.Now()
	l.Close()
	if waited := time.Since(start); waited > retryPauses[0]/2 {
		t.Errorf("closing waited %v for a retry", waited)
	}
}

// replicas returns limiters with separate connections and a new project.
func replicas(t *testing.T, requests, tokens, concurrent int) (a, b *Limiter, c domain.Caller) {
	t.Helper()
	url := os.Getenv("SWITCHYARD_TEST_REDIS_URL")
	if url == "" {
		t.Skip("needs SWITCHYARD_TEST_REDIS_URL, which make test-integration sets")
	}
	open := func() *Limiter {
		l, err := OpenLimiter(url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		return l
	}
	c = domain.Caller{ProjectID: "test_" + rand.Text(), Limits: domain.Limits{RequestsPerMinute: requests, TokensPerMinute: tokens, ConcurrentRequests: concurrent}}
	a, b = open(), open()
	t.Cleanup(func() { a.client.Del(context.Background(), keys(c)...) })
	return a, b, c
}

// over checks that an error names a limit, and returns its delay.
func over(t *testing.T, err error, limit string) time.Duration {
	t.Helper()
	var e *domain.LimitError
	if !errors.As(err, &e) || e.Limit != limit || e.RetryAfter <= 0 {
		t.Fatalf("got %v, want the %s limit with a delay", err, limit)
	}
	return e.RetryAfter
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// TestIntegrationAtomic races two replicas for each limit in turn.
func TestIntegrationAtomic(t *testing.T) {
	for limit, l := range map[string]domain.Limits{
		// The buckets refill too slowly to admit one more during the test.
		"requests":    {RequestsPerMinute: 20, TokensPerMinute: 1e9, ConcurrentRequests: 1e9},
		"tokens":      {RequestsPerMinute: 1e9, TokensPerMinute: 200, ConcurrentRequests: 1e9},
		"concurrency": {RequestsPerMinute: 1e9, TokensPerMinute: 1e9, ConcurrentRequests: 20},
	} {
		t.Run(limit, func(t *testing.T) {
			a, b, c := replicas(t, 1, 1, 1)
			c.Limits = l
			var admitted, refused atomic.Int32
			var wg sync.WaitGroup
			for i := range 200 {
				replica := []*Limiter{a, b}[i%2]
				wg.Go(func() {
					err := replica.Acquire(t.Context(), c, fmt.Sprint(i), 10, time.Minute)
					var e *domain.LimitError
					if err == nil {
						admitted.Add(1)
					} else if errors.As(err, &e) && e.Limit == limit {
						refused.Add(1)
					} else {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			if admitted.Load() != 20 || refused.Load() != 180 {
				t.Errorf("admitted %d and refused %d of 200, want 20", admitted.Load(), refused.Load())
			}
		})
	}
}

func TestIntegrationRefusalTakesNothing(t *testing.T) {
	a, _, c := replicas(t, 2, 100, 1)
	ctx := t.Context()
	ok(t, a.Acquire(ctx, c, "1", 10, time.Minute))
	for range 5 {
		over(t, a.Acquire(ctx, c, "2", 10, time.Minute), "concurrency")
	}
	ok(t, a.Settle(ctx, c, "1", 0))
	ok(t, a.Acquire(ctx, c, "2", 90, time.Minute)) // Both buckets still have the rest.
	ok(t, a.Settle(ctx, c, "2", 0))

	// Another project is not affected, and the longest wait is reported.
	delay := over(t, a.Acquire(ctx, c, "3", 100, time.Minute), "tokens")
	if delay < 50*time.Second || delay > time.Minute {
		t.Errorf("wait for a full bucket: %v", delay)
	}
	other := c
	other.ProjectID += "_other"
	t.Cleanup(func() { a.client.Del(context.Background(), keys(other)...) })
	ok(t, a.Acquire(ctx, other, "3", 100, time.Minute))
}

func TestIntegrationRefill(t *testing.T) {
	a, b, c := replicas(t, 300, 1e6, 1000) // One request every 200 ms.
	ctx := t.Context()
	for i := range 300 {
		if err := a.Acquire(ctx, c, fmt.Sprint(i), 1, time.Minute); err != nil {
			break
		}
	}
	var delay time.Duration
	for i := range 5 { // The loop above may have taken long enough for a refill.
		if err := b.Acquire(ctx, c, fmt.Sprint("more", i), 1, time.Minute); err != nil {
			delay = over(t, err, "requests")
			break
		}
	}
	if delay == 0 || delay > 201*time.Millisecond {
		t.Fatalf("wait %v", delay)
	}
	time.Sleep(delay + 5*time.Millisecond)
	ok(t, b.Acquire(ctx, c, "later", 1, time.Minute))

	// A lower limit applies to what is left.
	c.Limits.RequestsPerMinute = 1
	over(t, a.Acquire(ctx, c, "lowered", 1, time.Minute), "requests")
}

func TestIntegrationSettle(t *testing.T) {
	a, b, c := replicas(t, 1000, 6000, 10) // 100 tokens a second.
	ctx := t.Context()
	ok(t, a.Acquire(ctx, c, "1", 6000, time.Minute))
	over(t, b.Acquire(ctx, c, "2", 1000, time.Minute), "tokens")
	ok(t, a.Settle(ctx, c, "1", 5000)) // It used 1000.
	ok(t, b.Acquire(ctx, c, "2", 5000, time.Minute))

	// It used 6000 more than expected, which takes a minute to earn back.
	ok(t, b.Settle(ctx, c, "2", -6000))
	delay := over(t, a.Acquire(ctx, c, "3", 1, time.Minute), "tokens")
	if delay < 55*time.Second || delay > time.Minute+time.Second {
		t.Errorf("wait after overuse: %v", delay)
	}
	// Nothing can be returned beyond a full bucket.
	ok(t, b.Settle(ctx, c, "2", 1e6))
	ok(t, a.Acquire(ctx, c, "4", 6000, time.Minute))
	over(t, a.Acquire(ctx, c, "5", 1000, time.Minute), "tokens")

	for _, key := range keys(c) {
		if ttl := a.client.PTTL(ctx, key).Val(); ttl <= 0 || ttl > 2*time.Minute {
			t.Errorf("%s stays for %v", key, ttl)
		}
	}
}

func TestIntegrationPermitExpires(t *testing.T) {
	a, b, c := replicas(t, 1000, 1000, 2)
	ctx := t.Context()
	ok(t, a.Acquire(ctx, c, "long", 1, time.Minute))
	ok(t, a.Acquire(ctx, c, "crashed", 1, time.Second)) // Must not shorten the other.
	over(t, b.Acquire(ctx, c, "next", 1, time.Minute), "concurrency")
	time.Sleep(time.Second + 10*time.Millisecond)
	ok(t, b.Acquire(ctx, c, "next", 1, time.Minute))
	over(t, b.Acquire(ctx, c, "another", 1, time.Minute), "concurrency")
}

// level reads a bucket as it was last saved.
func level(t *testing.T, l *Limiter, c domain.Caller, bucket string) float64 {
	t.Helper()
	n, err := strconv.ParseFloat(l.client.HGet(t.Context(), keys(c)[0], bucket).Val(), 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// A request that began under older limits must not bring them back.
func TestIntegrationChangedLimits(t *testing.T) {
	a, b, old := replicas(t, 10, 100, 10)
	ctx := t.Context()
	changed := func(requests, tokens int) domain.Caller {
		c := old
		c.Limits.RequestsPerMinute, c.Limits.TokensPerMinute = requests, tokens
		return c
	}
	ok(t, a.Acquire(ctx, old, "1", 10, time.Minute))
	ok(t, a.Acquire(ctx, old, "2", 10, time.Minute))
	time.Sleep(50 * time.Millisecond)
	ok(t, b.Acquire(ctx, changed(60_000, 6_000_000), "raised", 1, time.Minute)) // Earns 5000 tokens.
	requests, tokens := level(t, a, old, "requests"), level(t, a, old, "tokens")
	ok(t, a.Settle(ctx, old, "1", 0))
	if r, n := level(t, a, old, "requests"), level(t, a, old, "tokens"); r < requests || n < tokens || tokens < 1000 {
		t.Errorf("after raising: %.0f requests and %.0f tokens became %.0f and %.0f", requests, tokens, r, n)
	}
	ok(t, b.Acquire(ctx, changed(5, 50), "lowered", 1, time.Minute))
	ok(t, a.Settle(ctx, old, "2", 100))
	if r, n := level(t, a, old, "requests"), level(t, a, old, "tokens"); r > 5 || n > 50 {
		t.Errorf("after lowering: %.0f requests and %.0f tokens", r, n)
	}
}

// slowProxy can hold back what clients send, or lose their connections. It
// delivers what it held even if the client has given up, as a stalled server
// would still read it.
type slowProxy struct {
	mu   sync.Mutex
	lose bool
	held sync.RWMutex // Locked to hold data back.
}

func (p *slowProxy) setLose(lose bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lose = lose
}

func (p *slowProxy) serve(ln net.Listener, target string) {
	for {
		client, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer client.Close()
			server, err := net.Dial("tcp", target)
			if err != nil {
				return
			}
			defer server.Close()
			go func() {
				buf := make([]byte, 4096)
				for {
					n, err := server.Read(buf)
					if err != nil {
						return
					}
					client.Write(buf[:n])
				}
			}()
			buf := make([]byte, 4096)
			for {
				n, err := client.Read(buf)
				if err != nil {
					return
				}
				p.mu.Lock()
				lose := p.lose
				p.mu.Unlock()
				if lose {
					return
				}
				p.held.RLock() // Waits until the data may pass.
				//lint:ignore SA2001 the lock is only a gate
				p.held.RUnlock()
				server.Write(buf[:n])
				time.Sleep(time.Millisecond) // Lets the server read it before the connection ends.
			}
		}()
	}
}

// Redis can run a command after the gateway stopped waiting for it, or never
// receive it.
func TestIntegrationLostCommands(t *testing.T) {
	for name, tc := range map[string]struct {
		settles, lose bool
		used          float64
	}{
		"late admission":  {false, false, 0},
		"late settlement": {true, false, 1000},
		"lost settlement": {true, true, 1000},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, direct, c := replicas(t, 10, 6000, 1)
			u, err := url.Parse(os.Getenv("SWITCHYARD_TEST_REDIS_URL"))
			if err != nil {
				t.Fatal("invalid Redis URL")
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			p := &slowProxy{}
			go p.serve(ln, u.Host)
			u.Host = ln.Addr().String()
			l, err := OpenLimiter(u.String())
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			l.pauses = []time.Duration{500 * time.Millisecond, 500 * time.Millisecond}

			// Loads the scripts, so that one round trip is enough below.
			warm := c
			warm.ProjectID += "_warm"
			t.Cleanup(func() { direct.client.Del(context.Background(), keys(warm)...) })
			ok(t, l.Acquire(t.Context(), warm, "0", 1, time.Minute))
			ok(t, l.Settle(t.Context(), warm, "0", 0))

			brief := func() context.Context {
				ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
				t.Cleanup(cancel)
				return ctx
			}
			start := time.Now()
			if tc.settles {
				ok(t, l.Acquire(t.Context(), c, "r", 5000, time.Minute))
			}
			if tc.lose {
				p.setLose(true)
			} else {
				p.held.Lock()
			}
			var over *domain.LimitError
			if tc.settles {
				err = l.Settle(brief(), c, "r", 4000)
			} else {
				err = l.Acquire(brief(), c, "r", 5000, time.Minute)
			}
			if tc.lose {
				p.setLose(false)
			} else {
				p.held.Unlock()
			}
			if err == nil || errors.As(err, &over) {
				t.Fatalf("during the stall: %v", err)
			}
			if !tc.settles {
				for begin := time.Now(); direct.client.ZCard(t.Context(), keys(c)[1]).Val() != 1; time.Sleep(5 * time.Millisecond) {
					if time.Since(begin) > l.pauses[0] {
						t.Fatal("the late command was not run")
					}
				}
			}
			l.retries.Wait()
			if n := direct.client.ZCard(t.Context(), keys(c)[1]).Val(); n != 0 {
				t.Errorf("%d permits held", n)
			}
			// Only what was earned meanwhile is on top, so nothing was returned twice.
			earned := 100 * time.Since(start).Seconds()
			if n := level(t, direct, c, "tokens"); n > 6000-tc.used+earned+1 || n < 6000-tc.used-1 {
				t.Errorf("%.0f tokens left, want about %.0f", n, 6000-tc.used)
			}
			if n := level(t, direct, c, "requests"); !tc.settles && n < 9.9 {
				t.Errorf("the refused request counts: %.1f left", n)
			}
		})
	}
}

func TestMayHaveRun(t *testing.T) {
	_, dial := net.Dial("tcp", "127.0.0.1:0")
	for err, want := range map[error]bool{
		dial:                     false,
		redis.ErrPoolTimeout:     true,
		context.DeadlineExceeded: true,
		&net.OpError{Op: "read", Err: os.ErrClosed}: true,
		redis.Nil: false,
	} {
		if got := mayHaveRun(fmt.Errorf("wrapped: %w", err)); got != want {
			t.Errorf("%v: %v", err, got)
		}
	}
}
