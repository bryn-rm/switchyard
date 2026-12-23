package providers

import (
	"context"

	"github.com/bryn-rm/switchyard/internal/domain"
)

// Provider handles one attempt. Capabilities takes the upstream model ID.
type Provider interface {
	ID() string
	Capabilities(model string) (domain.Capabilities, error)
	Complete(context.Context, domain.Request) (*domain.Response, error)
	Stream(context.Context, domain.Request) (Stream, error)
}

type Stream interface {
	Next(context.Context) (domain.StreamEvent, error)
	Close() error
}
