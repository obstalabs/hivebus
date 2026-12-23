//go:build unix

package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// WO-22: turns termination signals into context cancellation
func signalNotify(parent context.Context, signals ...os.Signal) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, signals...)
}

// WO-22: the server stops cleanly on interrupt or terminate
func signalNotifyContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}

	return signalNotify(ctx, os.Interrupt, syscall.SIGTERM)
}
