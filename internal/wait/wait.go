// Package wait pauses work that can be cancelled.
package wait

import (
	"context"
	"time"
)

// For returns after d, or with the context's error as soon as it ends.
func For(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}
