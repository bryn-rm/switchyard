package execution

import (
	"log/slog"
	"sync"
	"time"

	"github.com/bryn-rm/switchyard/internal/domain"
)

const (
	// failureLimit is how many failures in a row pause a model.
	failureLimit = 5
	// pauseTime is how long a pause lasts before one request may try again.
	pauseTime = 30 * time.Second
)

// verdict is what an attempt showed about a model and its provider.
type verdict int

const (
	inconclusive verdict = iota // Says nothing, such as a cancelled request.
	working
	// slow means that the gateway stopped waiting. The model may be healthy and
	// still reasoning, so this only extends a pause that other failures began.
	slow
	failing      // Pauses the model when repeated.
	modelDown    // Pauses the model at once.
	providerDown // Pauses all of the provider's models at once.
)

// health holds one circuit breaker for each model and each provider, in this
// process only. Its size is bounded by the registry.
type health struct {
	logger *slog.Logger

	mu        sync.Mutex
	models    map[string]*breaker
	providers map[string]*breaker
}

// breaker is closed until it pauses. When the pause is over it admits a single
// trial, whose verdict closes it or starts another pause. A trial that never
// ends holds others back only for the length of another pause.
type breaker struct {
	failures int
	paused   bool
	until    time.Time // When the next trial may start.
	cause    domain.ErrorKind
	// turn changes with every pause and recovery, so that an attempt from
	// before the change cannot affect the state after it.
	turn int
}

// permit lets one attempt start. It must be settled exactly once.
type permit struct {
	model, provider         *breaker
	modelTurn, providerTurn int
	names                   domain.Model
}

func newHealth(logger *slog.Logger) *health {
	return &health{logger: logger, models: map[string]*breaker{}, providers: map[string]*breaker{}}
}

func (h *health) breakers(m domain.Model) (model, provider *breaker) {
	find := func(all map[string]*breaker, name string) *breaker {
		if all[name] == nil {
			all[name] = &breaker{}
		}
		return all[name]
	}
	return find(h.models, m.ID), find(h.providers, m.Provider)
}

// admit returns the error that caused the pause while the model is paused.
func (h *health) admit(m domain.Model) (permit, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	model, provider := h.breakers(m)
	for _, b := range []*breaker{provider, model} {
		if b.blocked() {
			return permit{}, &domain.ProviderError{Kind: b.cause, Retryable: true, RetryAfter: time.Until(b.until)}
		}
	}
	for _, b := range []*breaker{provider, model} {
		b.until = time.Now().Add(pauseTime) // Matters only when this is a trial.
	}
	return permit{model, provider, model.turn, provider.turn, m}, nil
}

func (h *health) available(m domain.Model) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	model, provider := h.breakers(m)
	return !model.blocked() && !provider.blocked()
}

// begin ends a pause as soon as its trial has produced output, since a long
// stream would hold others back. Without a pause it changes nothing, so that a
// model whose streams keep breaking is still noticed. The attempt continues
// under the permit it returns.
func (h *health) begin(p permit) permit {
	h.mu.Lock()
	model := p.model.paused && p.model.settle(p.modelTurn, working, "")
	provider := p.provider.paused && p.provider.settle(p.providerTurn, working, "")
	if model {
		p.modelTurn = p.model.turn
	}
	if provider {
		p.providerTurn = p.provider.turn
	}
	h.mu.Unlock()
	if model {
		h.log("model", p.names.ID, working, "")
	}
	if provider {
		h.log("provider", p.names.Provider, working, "")
	}
	return p
}

// settle records the verdict on an admitted attempt.
func (h *health) settle(p permit, v verdict, cause domain.ErrorKind) {
	h.mu.Lock()
	model, provider := v, inconclusive
	switch v {
	case working:
		provider = working
	case providerDown:
		model, provider = inconclusive, providerDown
	}
	if p.provider.paused && p.provider.cause == domain.AuthFailed && keyAccepted(cause) {
		provider = working
	}
	modelChanged := p.model.settle(p.modelTurn, model, cause)
	providerChanged := p.provider.settle(p.providerTurn, provider, cause)
	h.mu.Unlock()
	if modelChanged {
		h.log("model", p.names.ID, model, cause)
	}
	if providerChanged {
		h.log("provider", p.names.Provider, provider, cause)
	}
}

// keyAccepted reports whether a failure shows that the provider accepted the
// gateway's key. It does not show that an exhausted account has credit again.
func keyAccepted(kind domain.ErrorKind) bool {
	switch kind {
	case domain.Forbidden, domain.RateLimited, domain.Rejected:
		return true
	}
	return false
}

func (h *health) log(scope, name string, v verdict, cause domain.ErrorKind) {
	if v == working {
		h.logger.Info(scope+" recovered", slog.String(scope, name))
		return
	}
	h.logger.Warn(scope+" paused", slog.String(scope, name), slog.String("error_kind", string(cause)), slog.String("pause", pauseTime.String()))
}

func (b *breaker) blocked() bool { return b.paused && time.Now().Before(b.until) }

// settle reports whether the breaker paused or recovered.
func (b *breaker) settle(turn int, v verdict, cause domain.ErrorKind) bool {
	if b.turn != turn {
		return false
	}
	switch v {
	case inconclusive:
		b.until = time.Now() // The next request takes over the trial.
		return false
	case working:
		recovered := b.paused
		*b = breaker{turn: b.turn}
		if recovered {
			b.turn++
		}
		return recovered
	case slow:
		if !b.paused {
			return false
		}
	case failing:
		if b.failures++; b.failures < failureLimit && !b.paused {
			return false
		}
	}
	*b = breaker{paused: true, until: time.Now().Add(pauseTime), cause: cause, turn: b.turn + 1}
	return true
}
