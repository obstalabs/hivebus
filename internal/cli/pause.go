package cli

import (
	"context"
	"time"
)

// WO-538@v1: sleeps for wait, or for what is left before the deadline when that is less, and no longer than ctx lives
func pause(ctx context.Context, sleep func(time.Duration), wait, left time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	slept := make(chan struct{})
	go func() {
		defer close(slept)
		sleep(max(min(wait, left), 0))
	}()
	select {
	case <-slept:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}
