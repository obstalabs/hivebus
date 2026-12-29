//go:build windows

package cli

import (
	"context"
	"os"
	"os/signal"
)

// WO-22: turns termination signals into context cancellation
func signalNotify(parent context.Context, signals ...os.Signal) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, signals...)
}

// WO-22: on Windows only the interrupt signal is watched
func signalNotifyContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}

	return signalNotify(ctx, os.Interrupt)
}

// WO-518@v1: there is no hang-up signal here
func answerSignalContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return signalNotifyContext(ctx)
}
