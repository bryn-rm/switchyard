package admission

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"

	"github.com/bryn-rm/switchyard/internal/domain"
)

// concurrencyDelay is a guess, since nobody knows when a request will finish.
const concurrencyDelay = time.Second

// retryPauses are the waits before each further try to settle a request. They
// outlast a stall of a few seconds.
var retryPauses = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}

// Each project has two keys. The braces keep both on one node of a cluster.
//
//	switchyard:{ID}:buckets  hash: level of each bucket, when it was right, and its limits
//	switchyard:{ID}:permits  sorted set: request IDs by the time they expire
//
// Both expire once they say no more than their absence would. Redis runs a
// script without interruption, and its clock is the only one used, so replicas
// always agree.
const buckets = `
local clock = redis.call('TIME')
local now = clock[1] * 1000 + math.floor(clock[2] / 1000)
local saved = redis.call('HMGET', KEYS[1], 'requests', 'tokens', 'at', 'rpm', 'tpm')
local rpm, tpm, requests, tokens
local function refill(r, t)
  rpm, tpm = r, t
  local elapsed = math.max(0, now - (tonumber(saved[3]) or now))
  requests = math.min(rpm, (tonumber(saved[1]) or rpm) + elapsed * rpm / 60000)
  tokens = math.min(tpm, (tonumber(saved[2]) or tpm) + elapsed * tpm / 60000)
end
local function save()
  redis.call('HSET', KEYS[1], 'requests', requests, 'tokens', tokens, 'at', now, 'rpm', rpm, 'tpm', tpm)
  local full = math.max((rpm - requests) / rpm, (tpm - tokens) / tpm) * 60000
  redis.call('PEXPIRE', KEYS[1], math.ceil(full) + 1000)
end
`

// acquire takes from both buckets and adds a permit, or changes nothing and
// returns the limit with the longest wait.
var acquire = redis.NewScript(buckets + `
refill(tonumber(ARGV[1]), tonumber(ARGV[2]))
local cost, permits, id, ttl = tonumber(ARGV[3]), tonumber(ARGV[4]), ARGV[5], tonumber(ARGV[6])
redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', now)
local limit, delay = '', 0
if redis.call('ZCARD', KEYS[2]) >= permits then
  limit = 'concurrency'
end
if requests < 1 then
  limit, delay = 'requests', (1 - requests) * 60000 / rpm
end
if tokens < cost and (cost - tokens) * 60000 / tpm > delay then
  limit, delay = 'tokens', (cost - tokens) * 60000 / tpm
end
if limit ~= '' then
  return {limit, math.ceil(delay)}
end
requests, tokens = requests - 1, tokens - cost
save()
redis.call('ZADD', KEYS[2], now + ttl, id)
if redis.call('PTTL', KEYS[2]) < ttl then
  redis.call('PEXPIRE', KEYS[2], ttl)
end
return {'', 0}
`)

// settle ends a permit and corrects the buckets. The token bucket can go below
// zero, which delays the project's next requests. The request may have started
// under other limits than the project has now, so the bucket's own ones count.
//
// A retry says "held". It changes nothing without the permit, since then an
// earlier command has settled the request after all, or never admitted it.
var settle = redis.NewScript(buckets + `
if redis.call('ZREM', KEYS[2], ARGV[3]) == 0 and ARGV[6] == 'held' then
  return 0
end
refill(tonumber(saved[4]) or tonumber(ARGV[1]), tonumber(saved[5]) or tonumber(ARGV[2]))
tokens = math.min(tpm, tokens + tonumber(ARGV[4]))
requests = math.min(rpm, requests + tonumber(ARGV[5]))
save()
return 1
`)

// Limiter keeps the limits that all replicas share in Redis.
type Limiter struct{ client *redis.Client }

// silent drops the client's own log lines, which are not structured. Its errors
// are returned as well.
type silent struct{}

func (silent) Printf(context.Context, string, ...any) {}

// OpenLimiter checks the URL but does not connect yet.
func OpenLimiter(url string) (*Limiter, error) {
	o, err := redis.ParseURL(url)
	if err != nil {
		return nil, errors.New("invalid Redis URL") // The cause can repeat the password.
	}
	redis.SetLogger(silent{})
	o.ContextTimeoutEnabled = true
	// A script that ran but whose reply was lost must not run twice. retry
	// deals with those.
	o.MaxRetries = -1
	o.DialerRetries = 1
	o.DisableIdentity = true
	o.MaintNotificationsConfig = &maintnotifications.Config{Mode: maintnotifications.ModeDisabled}
	return &Limiter{redis.NewClient(o)}, nil
}

func (l *Limiter) Close() error { return l.client.Close() }

// Acquire admits a request that is expected to use a number of tokens. Its
// permit ends with Settle, or after the lifetime if this process dies first.
func (l *Limiter) Acquire(ctx context.Context, c domain.Caller, id string, tokens int, lifetime time.Duration) error {
	reply, err := acquire.Run(ctx, l.client, keys(c), c.Limits.RequestsPerMinute, c.Limits.TokensPerMinute,
		tokens, c.Limits.ConcurrentRequests, id, lifetime.Milliseconds()).Slice()
	if err != nil {
		if mayHaveRun(err) {
			go l.retry(c, id, tokens, 1) // The request is refused, so return all.
		}
		return err
	}
	if len(reply) != 2 {
		return fmt.Errorf("unexpected reply of %d values", len(reply))
	}
	limit, ok := reply[0].(string)
	delay, isInt := reply[1].(int64)
	if !ok || !isInt {
		return errors.New("unexpected reply")
	}
	if limit == "" {
		return nil
	}
	e := &domain.LimitError{Limit: limit, RetryAfter: time.Duration(delay) * time.Millisecond}
	if limit == "concurrency" {
		e.RetryAfter = concurrencyDelay
	}
	return e
}

// Settle ends the permit and returns unused tokens, or takes more if unused is
// negative. After an error, it tries again in the background.
func (l *Limiter) Settle(ctx context.Context, c domain.Caller, id string, unused int) error {
	_, err := l.settle(ctx, c, id, unused, 0, "")
	if err != nil {
		go l.retry(c, id, unused, 0)
	}
	return err
}

// settle reports whether it changed anything.
func (l *Limiter) settle(ctx context.Context, c domain.Caller, id string, tokens, requests int, condition string) (bool, error) {
	return settle.Run(ctx, l.client, keys(c), c.Limits.RequestsPerMinute, c.Limits.TokensPerMinute, id, tokens, requests, condition).Bool()
}

// retry settles a request whose permit Redis may still hold, or may yet grant
// when it gets to a command that this process gave up on. It therefore goes on
// when there is no permit. If every try fails, the permit expires.
func (l *Limiter) retry(c domain.Caller, id string, tokens, requests int) {
	for _, pause := range retryPauses {
		time.Sleep(pause)
		ctx, cancel := context.WithTimeout(context.Background(), limitTimeout)
		done, err := l.settle(ctx, c, id, tokens, requests, "held")
		cancel()
		if done || errors.Is(err, redis.ErrClosed) {
			return
		}
	}
}

// mayHaveRun is false for errors that Redis itself returned and for failures to
// connect. Otherwise the command may have arrived.
func mayHaveRun(err error) bool {
	var refused redis.Error
	var network *net.OpError
	return !errors.As(err, &refused) && !(errors.As(err, &network) && network.Op == "dial")
}

func keys(c domain.Caller) []string {
	p := "switchyard:{" + c.ProjectID + "}:"
	return []string{p + "buckets", p + "permits"}
}
